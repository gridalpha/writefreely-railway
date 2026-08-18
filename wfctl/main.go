// wfctl prepares a WriteFreely container on Railway before the server starts.
//
// WriteFreely has no environment-variable configuration: it reads config.ini,
// and its Admin → Settings page writes that same file back at runtime. It also
// needs four 32-byte encryption keys that must never change, or every session
// and every encrypted subscriber address becomes unreadable.
//
// wfctl therefore does four things on every boot:
//
//	keys      derive the four keys (and the OAuth hash seed) by HMAC from one
//	          operator secret, so they are identical on every container
//	config    seed config.ini on first boot, and afterwards refresh only the
//	          keys the platform owns — leaving the admin's settings alone
//	provision create the application database and its own scoped MySQL user
//	waitdb    block until that user can actually connect
//
// It then reports whether the schema and the first admin already exist, so the
// entrypoint knows whether to run `db init` or `db migrate`, and whether to
// create the admin account.
package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	"gopkg.in/ini.v1"
)

const (
	keyBytes  = 32
	stateFile = "/tmp/wfctl-state.env"
)

// keyFiles maps each key file WriteFreely loads to the HMAC label it is
// derived from. The labels are part of the on-disk contract: changing one
// changes that key and invalidates whatever it protected.
var keyFiles = map[string]string{
	"email.aes256":        "writefreely/email-key/v1",
	"cookies_auth.aes256": "writefreely/cookie-auth-key/v1",
	"cookies_enc.aes256":  "writefreely/cookie-enc-key/v1",
	"csrf.aes256":         "writefreely/csrf-key/v1",
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "wfctl: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	secret := os.Getenv("WRITEFREELY_KEYS_SECRET")
	if strings.TrimSpace(secret) == "" {
		return fmt.Errorf("WRITEFREELY_KEYS_SECRET is required: it seeds every encryption key, so the app cannot start without it")
	}

	dataDir := env("WRITEFREELY_DATA_DIR", "/data")
	cfgPath := filepath.Join(dataDir, "config.ini")

	if err := writeKeys(dataDir, secret); err != nil {
		return err
	}

	dbName := env("WRITEFREELY_DB_NAME", "writefreely")
	dbUser := env("WRITEFREELY_DB_USER", "writefreely")
	dbPass := derive(secret, "writefreely/mysql-password/v1")

	dsnRoot, err := rootDSN()
	if err != nil {
		return err
	}
	host, port, err := hostPort(dsnRoot)
	if err != nil {
		return err
	}

	if err := provision(dsnRoot, dbName, dbUser, dbPass); err != nil {
		return err
	}

	if err := writeConfig(cfgPath, dataDir, secret, host, port, dbName, dbUser, dbPass); err != nil {
		return err
	}

	db, err := waitDB(appDSN(dbUser, dbPass, host, port, dbName))
	if err != nil {
		return err
	}
	defer db.Close()

	schema := "missing"
	if tableExists(db, dbName, "users") {
		schema = "present"
	}
	admin := "missing"
	if schema == "present" && rowsExist(db, "SELECT 1 FROM users LIMIT 1") {
		admin = "present"
	}

	fmt.Printf("wfctl: schema=%s admin=%s database=%s user=%s\n", schema, admin, dbName, dbUser)
	return os.WriteFile(stateFile,
		[]byte(fmt.Sprintf("WF_SCHEMA=%s\nWF_ADMIN=%s\n", schema, admin)), 0o600)
}

// ---------------------------------------------------------------- keys

// derive returns a deterministic 32-byte key as hex. HMAC needs no
// coordination, so every replica and every redeploy computes the same value
// from the same secret.
func derive(secret, label string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(label))
	return hex.EncodeToString(m.Sum(nil))
}

func writeKeys(dataDir, secret string) error {
	dir := filepath.Join(dataDir, "keys")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create keys dir: %w", err)
	}
	for name, label := range keyFiles {
		raw, err := hex.DecodeString(derive(secret, label))
		if err != nil {
			return err
		}
		if len(raw) != keyBytes {
			return fmt.Errorf("derived %s is %d bytes, want %d", name, len(raw), keyBytes)
		}
		if err := os.WriteFile(filepath.Join(dir, name), raw, 0o600); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	fmt.Printf("wfctl: derived %d encryption keys into %s\n", len(keyFiles), dir)
	return nil
}

// ---------------------------------------------------------------- database

func rootDSN() (string, error) {
	raw := os.Getenv("MYSQL_ROOT_URL")
	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("MYSQL_ROOT_URL is required: it is used once per boot to create the application database and its scoped user")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("parse MYSQL_ROOT_URL: %w", err)
	}
	pass, _ := u.User.Password()
	// No default database: the one we are about to create may not exist yet.
	return fmt.Sprintf("%s:%s@tcp(%s)/?charset=utf8mb4&parseTime=true&timeout=10s",
		u.User.Username(), pass, u.Host), nil
}

func hostPort(dsn string) (string, int, error) {
	lo := strings.Index(dsn, "tcp(")
	hi := strings.Index(dsn, ")/")
	if lo < 0 || hi < 0 {
		return "", 0, fmt.Errorf("cannot read host from DSN")
	}
	hp := dsn[lo+4 : hi]
	h, p, found := strings.Cut(hp, ":")
	if !found {
		return hp, 3306, nil
	}
	n, err := strconv.Atoi(p)
	if err != nil {
		return "", 0, fmt.Errorf("bad port %q: %w", p, err)
	}
	return h, n, nil
}

func appDSN(user, pass, host string, port int, name string) string {
	return fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=utf8mb4&parseTime=true&timeout=10s",
		user, pass, host, port, name)
}

// provision creates the application database and a user granted on that
// database alone. Railway's managed MySQL hands out root, and WriteFreely has
// no need for it — this keeps a compromise of the app away from every other
// database on the instance. Every statement is idempotent, so it re-runs
// safely on each deploy and repairs a rotated password.
func provision(dsn, name, user, pass string) error {
	db, err := waitDB(dsn)
	if err != nil {
		return fmt.Errorf("connect as root: %w", err)
	}
	defer db.Close()

	stmts := []string{
		fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s CHARACTER SET utf8mb4 COLLATE utf8mb4_general_ci", quoteID(name)),
		fmt.Sprintf("CREATE USER IF NOT EXISTS %s@'%%' IDENTIFIED BY %s", quoteStr(user), quoteStr(pass)),
		fmt.Sprintf("ALTER USER %s@'%%' IDENTIFIED BY %s", quoteStr(user), quoteStr(pass)),
		fmt.Sprintf("GRANT SELECT, INSERT, UPDATE, DELETE, CREATE, DROP, ALTER, INDEX, REFERENCES, "+
			"CREATE TEMPORARY TABLES, LOCK TABLES ON %s.* TO %s@'%%'", quoteID(name), quoteStr(user)),
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("provision (%s): %w", firstWords(s, 4), err)
		}
	}
	fmt.Printf("wfctl: provisioned database %s and scoped user %s\n", name, user)
	return nil
}

func waitDB(dsn string) (*sql.DB, error) {
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	var last error
	// Railway has no service ordering, so the database may still be booting.
	for i := 0; i < 60; i++ {
		if last = db.Ping(); last == nil {
			return db, nil
		}
		time.Sleep(3 * time.Second)
	}
	db.Close()
	return nil, fmt.Errorf("database never became reachable: %w", last)
}

func tableExists(db *sql.DB, schema, table string) bool {
	return rowsExist(db,
		"SELECT 1 FROM information_schema.tables WHERE table_schema = ? AND table_name = ? LIMIT 1",
		schema, table)
}

func rowsExist(db *sql.DB, q string, args ...any) bool {
	var one int
	err := db.QueryRow(q, args...).Scan(&one)
	return err == nil
}

func quoteID(s string) string  { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
func quoteStr(s string) string { return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(s) + "'" }

func firstWords(s string, n int) string {
	f := strings.Fields(s)
	if len(f) > n {
		f = f[:n]
	}
	return strings.Join(f, " ")
}

// ---------------------------------------------------------------- config.ini

// writeConfig seeds config.ini on first boot and afterwards refreshes only the
// keys the platform owns. Everything under [app] is editable from the Admin
// dashboard, which saves it straight back to this file — so re-rendering those
// on every boot would silently revert the operator's own settings.
func writeConfig(path, dataDir, secret, dbHost string, dbPort int, dbName, dbUser, dbPass string) error {
	first := false
	if _, err := os.Stat(path); os.IsNotExist(err) {
		first = true
	} else if err != nil {
		return err
	}

	cfg := ini.Empty()
	if !first {
		loaded, err := ini.Load(path)
		if err != nil {
			return fmt.Errorf("load %s: %w", path, err)
		}
		cfg = loaded
	}

	// Platform-owned: rewritten on every boot.
	set(cfg, "server", "port", env("PORT", "8080"))
	set(cfg, "server", "bind", env("WRITEFREELY_BIND", "0.0.0.0"))
	set(cfg, "server", "keys_parent_dir", dataDir)
	set(cfg, "server", "hash_seed", derive(secret, "writefreely/hash-seed/v1"))
	set(cfg, "server", "templates_parent_dir", "")
	set(cfg, "server", "static_parent_dir", "")
	set(cfg, "server", "pages_parent_dir", "")

	set(cfg, "database", "type", "mysql")
	set(cfg, "database", "host", dbHost)
	set(cfg, "database", "port", strconv.Itoa(dbPort))
	set(cfg, "database", "database", dbName)
	set(cfg, "database", "username", dbUser)
	set(cfg, "database", "password", dbPass)
	// Railway's private network is not routable from outside the environment,
	// and its managed MySQL presents a self-signed certificate that Go's
	// driver would reject.
	set(cfg, "database", "tls", "false")

	// The public URL decides every federation actor URL and every generated
	// link, so it always follows the Railway domain.
	set(cfg, "app", "host", env("WRITEFREELY_HOST", "http://localhost:8080"))

	// Mail settings come from a sibling service, not the admin UI.
	set(cfg, "email", "smtp_host", os.Getenv("WRITEFREELY_SMTP_HOST"))
	set(cfg, "email", "smtp_port", env("WRITEFREELY_SMTP_PORT", "1025"))
	set(cfg, "email", "smtp_username", os.Getenv("WRITEFREELY_SMTP_USER"))
	set(cfg, "email", "smtp_password", os.Getenv("WRITEFREELY_SMTP_PASS"))
	set(cfg, "email", "smtp_enable_start_tls", env("WRITEFREELY_SMTP_STARTTLS", "false"))
	set(cfg, "email", "domain", os.Getenv("WRITEFREELY_MAILGUN_DOMAIN"))
	set(cfg, "email", "mailgun_private", os.Getenv("WRITEFREELY_MAILGUN_KEY"))

	if first {
		// Admin-owned: seeded once, then never touched again.
		set(cfg, "app", "site_name", env("WRITEFREELY_SITE_NAME", "WriteFreely"))
		set(cfg, "app", "site_description", env("WRITEFREELY_SITE_DESC", ""))
		set(cfg, "app", "single_user", env("WRITEFREELY_SINGLE_USER", "false"))
		set(cfg, "app", "open_registration", env("WRITEFREELY_OPEN_REGISTRATION", "false"))
		set(cfg, "app", "open_deletion", "false")
		set(cfg, "app", "user_invites", env("WRITEFREELY_USER_INVITES", "admin"))
		set(cfg, "app", "max_blogs", env("WRITEFREELY_MAX_BLOGS", "10"))
		set(cfg, "app", "min_username_len", "3")
		set(cfg, "app", "federation", env("WRITEFREELY_FEDERATION", "true"))
		set(cfg, "app", "public_stats", env("WRITEFREELY_PUBLIC_STATS", "true"))
		set(cfg, "app", "local_timeline", env("WRITEFREELY_LOCAL_TIMELINE", "true"))
		set(cfg, "app", "private", env("WRITEFREELY_PRIVATE", "false"))
		set(cfg, "app", "update_checks", env("WRITEFREELY_UPDATE_CHECKS", "true"))
		set(cfg, "app", "default_visibility", env("WRITEFREELY_DEFAULT_VISIBILITY", "public"))
		set(cfg, "app", "theme", env("WRITEFREELY_THEME", "write"))
		set(cfg, "app", "editor", "")
		set(cfg, "app", "landing", "")
		set(cfg, "app", "disable_js", "false")
		set(cfg, "app", "webfonts", "true")
		set(cfg, "app", "simple_nav", "false")
		set(cfg, "app", "wf_modesty", "false")
		set(cfg, "app", "chorus", "false")
		set(cfg, "app", "forest", "false")
		set(cfg, "app", "disable_drafts", "false")
		set(cfg, "app", "monetization", "false")
		set(cfg, "app", "notes_only", "false")
	}

	if err := cfg.SaveTo(path); err != nil {
		return fmt.Errorf("save %s: %w", path, err)
	}
	// WriteFreely's own config.Save chmods to 0600 (GHSA-jgpr-4649-rf4p); this
	// file holds the database password, so match it.
	if err := os.Chmod(path, 0o600); err != nil {
		return err
	}
	if first {
		fmt.Printf("wfctl: created %s\n", path)
	} else {
		fmt.Printf("wfctl: refreshed platform settings in %s, kept admin settings\n", path)
	}
	return nil
}

func set(cfg *ini.File, section, key, value string) {
	cfg.Section(section).Key(key).SetValue(value)
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
