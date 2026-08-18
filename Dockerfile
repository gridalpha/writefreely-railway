# WriteFreely for Railway.
#
# Built from source rather than from a published image, for two reasons:
#
#   * v0.17.2 carries a critical fix for closed-registration instances
#     (an invalid invite code could still create an account), and its image
#     never reached the registry — the release build died in `npm install`
#     under QEMU arm64 emulation, which does not happen on a native amd64
#     builder like Railway's.
#   * `ghcr.io/writefreely/writefreely:latest` tracks the `develop` branch,
#     so it is not a release channel to pin a template to.

########################  WriteFreely, from the release tag  ##################
FROM golang:1.25-alpine3.22 AS writefreely

ARG WRITEFREELY_VERSION=v0.17.2

RUN apk -U upgrade \
    && apk add --no-cache git make g++ nodejs npm \
    && npm install -g less less-plugin-clean-css

WORKDIR /src
RUN git clone --depth 1 --branch "${WRITEFREELY_VERSION}" \
        https://github.com/writefreely/writefreely.git .

# The bundled LESS toolchain still needs OpenSSL's legacy provider, and the
# Makefile stamps the version from `git describe`.
ENV GO111MODULE=on
ENV NODE_OPTIONS=--openssl-legacy-provider
RUN cat ossl_legacy.cnf > /etc/ssl/openssl.cnf \
    && make build \
    && make ui \
    && ./cmd/writefreely/writefreely --version

########################  wfctl, the boot-time helper  ########################
FROM golang:1.25-alpine3.22 AS wfctl

WORKDIR /src
COPY wfctl/ ./
RUN go mod tidy \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/wfctl .

########################  runtime  ############################################
FROM alpine:3.22

RUN apk -U upgrade \
    && apk add --no-cache ca-certificates tini su-exec tzdata \
    && addgroup -g 1000 -S writefreely \
    && adduser -u 1000 -S -D -H -G writefreely -s /bin/sh writefreely

WORKDIR /app

# WriteFreely resolves templates/, static/ and pages/ relative to its working
# directory when the *_parent_dir settings are empty.
COPY --from=writefreely /src/cmd/writefreely/writefreely /usr/local/bin/writefreely
COPY --from=writefreely /src/templates /app/templates
COPY --from=writefreely /src/static    /app/static
COPY --from=writefreely /src/pages     /app/pages
COPY --from=wfctl       /out/wfctl     /usr/local/bin/wfctl
COPY entrypoint.sh                     /usr/local/bin/entrypoint.sh
RUN chmod 0755 /usr/local/bin/entrypoint.sh

ENV WRITEFREELY_DATA_DIR=/data
EXPOSE 8080

# Starts as root only so the entrypoint can take ownership of the Railway
# volume; it drops to the writefreely user with su-exec before anything runs.
USER root
ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/entrypoint.sh"]
