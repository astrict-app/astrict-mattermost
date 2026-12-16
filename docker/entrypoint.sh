#!/bin/sh
set -eu

# Astrict Mattermost runtime entrypoint.
# Translates Astrict-injected runtime, Postgres, and S3 environment variables
# into Mattermost MM_* configuration variables without overriding explicit MM_* values.

export ASTRICT_AUTH_ENABLED="${ASTRICT_AUTH_ENABLED:-true}"
export MM_CONFIG="${MM_CONFIG:-/mattermost/config/config.json}"
export MM_SERVICESETTINGS_LISTENADDRESS="${MM_SERVICESETTINGS_LISTENADDRESS:-:${PORT:-8065}}"
export MM_SERVICESETTINGS_ENABLELOCALMODE="${MM_SERVICESETTINGS_ENABLELOCALMODE:-false}"
export MM_SERVICESETTINGS_ENABLEDEVELOPER="${MM_SERVICESETTINGS_ENABLEDEVELOPER:-false}"

# SiteURL: prefer explicit MM_SERVICESETTINGS_SITEURL, then Astrict/generic public URL env vars.
if [ -z "${MM_SERVICESETTINGS_SITEURL:-}" ]; then
    if [ -n "${ASTRICT_PUBLIC_URL:-}" ]; then
        export MM_SERVICESETTINGS_SITEURL="${ASTRICT_PUBLIC_URL}"
    elif [ -n "${SITE_URL:-}" ]; then
        export MM_SERVICESETTINGS_SITEURL="${SITE_URL}"
    fi
fi

# Console logging only by default (read-only rootfs / container stdout).
export MM_LOGSETTINGS_ENABLECONSOLE="${MM_LOGSETTINGS_ENABLECONSOLE:-true}"
export MM_LOGSETTINGS_CONSOLEJSON="${MM_LOGSETTINGS_CONSOLEJSON:-true}"
export MM_LOGSETTINGS_ENABLEFILE="${MM_LOGSETTINGS_ENABLEFILE:-false}"

# Managed Postgres (Astrict injects DATABASE_URL on session port 5432).
if [ -n "${DATABASE_URL:-}" ]; then
    export MM_SQLSETTINGS_DRIVERNAME="${MM_SQLSETTINGS_DRIVERNAME:-postgres}"
    export MM_SQLSETTINGS_DATASOURCE="${MM_SQLSETTINGS_DATASOURCE:-${DATABASE_URL}}"
    # Match Astrict managed Postgres session pool (default_pool_size=2) so Go's
    # database/sql pool never starves behind idle session connections.
    export MM_SQLSETTINGS_MAXOPENCONNS="${MM_SQLSETTINGS_MAXOPENCONNS:-2}"
    export MM_SQLSETTINGS_MAXIDLECONNS="${MM_SQLSETTINGS_MAXIDLECONNS:-2}"
    # Derive a deterministic 32-char AtRestEncryptKey when config.json is ephemeral
    # and the user did not supply one explicitly.
    if [ -z "${MM_SQLSETTINGS_ATRESTENCRYPTKEY:-}" ]; then
        MM_SQLSETTINGS_ATRESTENCRYPTKEY="$(printf '%s' "${DATABASE_URL}" | sha256sum | cut -c1-32)"
        export MM_SQLSETTINGS_ATRESTENCRYPTKEY
    fi
fi

# Managed S3-compatible object storage (Astrict injects S3_ENDPOINT, S3_BUCKET,
# S3_REGION, AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY).
if [ -n "${S3_BUCKET:-}" ] && [ -n "${S3_ENDPOINT:-}" ]; then
    export MM_FILESETTINGS_DRIVERNAME="${MM_FILESETTINGS_DRIVERNAME:-amazons3}"
    export MM_FILESETTINGS_AMAZONS3BUCKET="${MM_FILESETTINGS_AMAZONS3BUCKET:-${S3_BUCKET}}"
    export MM_FILESETTINGS_AMAZONS3REGION="${MM_FILESETTINGS_AMAZONS3REGION:-${S3_REGION:-us-east-1}}"
    if [ -n "${AWS_ACCESS_KEY_ID:-}" ]; then
        export MM_FILESETTINGS_AMAZONS3ACCESSKEYID="${MM_FILESETTINGS_AMAZONS3ACCESSKEYID:-${AWS_ACCESS_KEY_ID}}"
    fi
    if [ -n "${AWS_SECRET_ACCESS_KEY:-}" ]; then
        export MM_FILESETTINGS_AMAZONS3SECRETACCESSKEY="${MM_FILESETTINGS_AMAZONS3SECRETACCESSKEY:-${AWS_SECRET_ACCESS_KEY}}"
    fi
    if [ -z "${MM_FILESETTINGS_AMAZONS3ENDPOINT:-}" ]; then
        case "${S3_ENDPOINT}" in
            https://*)
                export MM_FILESETTINGS_AMAZONS3SSL="${MM_FILESETTINGS_AMAZONS3SSL:-true}"
                endpoint="${S3_ENDPOINT#https://}"
                ;;
            http://*)
                export MM_FILESETTINGS_AMAZONS3SSL="${MM_FILESETTINGS_AMAZONS3SSL:-false}"
                endpoint="${S3_ENDPOINT#http://}"
                ;;
            *)
                export MM_FILESETTINGS_AMAZONS3SSL="${MM_FILESETTINGS_AMAZONS3SSL:-true}"
                endpoint="${S3_ENDPOINT}"
                ;;
        esac
        export MM_FILESETTINGS_AMAZONS3ENDPOINT="${endpoint%/}"
    fi
    export MM_FILESETTINGS_AMAZONS3SIGNV2="${MM_FILESETTINGS_AMAZONS3SIGNV2:-false}"
fi

# Seed an empty JSON object if config.json does not yet exist on an ephemeral writable mount.
if [ ! -f "${MM_CONFIG}" ]; then
    mkdir -p "$(dirname "${MM_CONFIG}")"
    printf '{}\n' > "${MM_CONFIG}"
fi

exec "$@"
