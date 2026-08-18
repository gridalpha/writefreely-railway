#!/bin/sh
# Prepare the volume, let wfctl build config.ini / keys / the scoped database
# user, bring the schema up to date, bootstrap the first admin, then hand the
# container to WriteFreely as an unprivileged user.
set -eu

DATA_DIR="${WRITEFREELY_DATA_DIR:-/data}"
CONFIG="$DATA_DIR/config.ini"
APP_USER="${WRITEFREELY_RUN_USER:-writefreely}"

# WriteFreely splits `user:password` on the first colon, so a password
# containing one silently becomes a different (shorter) password.
case "${WRITEFREELY_ADMIN_PASS:-}" in
*:*)
	echo "boot: WRITEFREELY_ADMIN_PASS must not contain a colon — WriteFreely parses credentials as user:password" >&2
	exit 1
	;;
esac

mkdir -p "$DATA_DIR"
chown -R "$APP_USER:$APP_USER" "$DATA_DIR"
echo "boot: uid=$(id -u) dropping to $APP_USER (uid $(id -u "$APP_USER")), data=$DATA_DIR"

as_app() { su-exec "$APP_USER" "$@"; }

# Derives the encryption keys, writes/refreshes config.ini, creates the
# application database and its scoped user, and reports what already exists.
as_app wfctl
# shellcheck disable=SC1091
. /tmp/wfctl-state.env

# Railway starts services in no particular order and runs the new container
# alongside the old one, so a migration can lose a race it will win on retry.
db_step() {
	i=1
	while [ "$i" -le 10 ]; do
		if as_app writefreely -c "$CONFIG" db "$1"; then
			return 0
		fi
		echo "boot: db $1 attempt $i failed, retrying in 6s"
		i=$((i + 1))
		sleep 6
	done
	echo "boot: db $1 did not succeed after 10 attempts" >&2
	return 1
}

if [ "${WF_SCHEMA:-missing}" = "missing" ]; then
	echo "boot: creating WriteFreely schema"
	db_step init
else
	echo "boot: applying WriteFreely migrations"
	db_step migrate
fi

if [ "${WF_ADMIN:-missing}" = "missing" ]; then
	if [ -n "${WRITEFREELY_ADMIN_USER:-}" ] && [ -n "${WRITEFREELY_ADMIN_PASS:-}" ]; then
		echo "boot: creating administrator ${WRITEFREELY_ADMIN_USER}"
		# Only "already exists" is benign — it means a container that started
		# alongside this one won the race. Every other failure leaves the
		# instance unadministrable, so surface it instead of swallowing it:
		# WriteFreely reserves a long list of usernames (admin, api, me, read,
		# new, user …) and rejects them with a message that is easy to miss.
		if out=$(as_app writefreely -c "$CONFIG" user create --admin \
			"${WRITEFREELY_ADMIN_USER}:${WRITEFREELY_ADMIN_PASS}" 2>&1); then
			echo "$out"
		else
			echo "$out" >&2
			case "$out" in
			*"already exists"*)
				echo "boot: administrator was created by another container"
				;;
			*)
				echo "boot: FATAL — could not create the administrator; fix WRITEFREELY_ADMIN_USER/PASS and redeploy" >&2
				exit 1
				;;
			esac
		fi
	else
		echo "boot: WARNING — no WRITEFREELY_ADMIN_USER/WRITEFREELY_ADMIN_PASS, this instance has no administrator" >&2
	fi
else
	echo "boot: administrator already exists"
fi

echo "boot: starting WriteFreely"
exec su-exec "$APP_USER" writefreely -c "$CONFIG"
