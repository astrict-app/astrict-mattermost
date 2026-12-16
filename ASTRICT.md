# Astrict Mattermost

Open-source **Mattermost Team Edition** (forked from `mattermost/mattermost` `v12.2.0`, **AGPLv3**, no enterprise code) pre-wired for **Astrict Forward Auth** and **Astrict Project Authorization (`access.yaml`)**.

When `ASTRICT_AUTH_ENABLED=true`, Mattermost delegates all user identity, login, session management, and global role/permission assignments to the Astrict platform:

- **Zero native login / signup / password / MFA UI:** Browser requests arrive through Astrict's gateway with trusted `X-Astrict-Auth-Type: session` and `X-Astrict-User-Id` headers. Native auth endpoints (`/api/v4/users/login`, `/logout`, `/password/*`, `/mfa/*`, `/roles`, `/active`, etc.) return `403`.
- **Just-in-time (JIT) user provisioning & real emails:** On first request (and via a 60-second background poll of `GET /workload/v1/members`), users are created/updated in Mattermost with their real Astrict email, display name, and auto-joined to the default workspace team (`workspace` by default).
- **Astrict `access.yaml` permission enforcement:** Mattermost queries Astrict's Workload Access API (`GET /workload/v1/projects/{project_id}/users/{user_id}/access`) with a 30-second cache and enforces `app.chat.*` permissions in `SessionHasPermissionTo` / `SessionHasPermissionToTeam`.
- **Automatic session revocation & WebSocket disconnect:** Synthetic sessions expire every 60 seconds, causing Mattermost WebSockets to re-validate membership against Astrict. The 60-second member directory sync also deactivates removed project members and revokes their active sessions/WebSockets.

---

## Quick Start (`astrict.yaml` + `access.yaml`)

### `astrict.yaml`

Replace `chat.astrict.app` with your desired hostname and replace the `/<project>/...` secret paths with the SQL and object-storage credential paths shown under **Storage → Credentials** in your Astrict project:

```yaml
version: 1

services:
  chat:
    kind: web
    image: registry.astrict.dev/astrict/mattermost:v12.2.0-astrict.1
    port: 8065
    health: /api/v4/system/ping
    routes:
      - https://chat.astrict.app
    public: false
    max_replicas: 1
    writable:
      - /mattermost/config
      - /mattermost/logs
      - /mattermost/plugins
      - /mattermost/client/plugins
      - /mattermost/data
      - /tmp
    secrets:
      - /my-chat/sql/default
      - /my-chat/object-storage/default
    env:
      MM_SERVICESETTINGS_SITEURL: "https://chat.astrict.app"
```

> **Note:** Astrict reserves `ASTRICT_*` environment variables in `astrict.yaml`. `ASTRICT_AUTH_ENABLED=true`, `ASTRICT_DEFAULT_TEAM_NAME=workspace`, and `ASTRICT_DEFAULT_TEAM_DISPLAY_NAME=Workspace` are already built in as defaults in `docker/entrypoint.sh`.

### `access.yaml`

```yaml
permissions:
  - key: app.chat.admin
    description: Full Mattermost System Admin access (System Console, settings, integrations)
  - key: app.chat.team.create
    description: Create additional Mattermost teams
  - key: app.chat.channel.create
    description: Create public and private channels
  - key: app.chat.channel.manage
    description: Manage, rename, archive, and delete channels

roles:
  - key: chat-admin
    name: Chat Admin
    permissions:
      - app.chat.admin
      - app.chat.team.create
      - app.chat.channel.create
      - app.chat.channel.manage
  - key: chat-member
    name: Chat Member
    permissions:
      - app.chat.channel.create
  - key: chat-viewer
    name: Chat Viewer
    permissions: []
```

---

## Permission Mapping

| Astrict permission (`access.yaml`) | Mattermost effect |
| --- | --- |
| `app.chat.admin` | Assigns `system_user system_admin` role; grants full System Console and all Mattermost permissions. |
| `app.chat.team.create` | Controls `create_team`. |
| `app.chat.channel.create` | Controls `create_public_channel` and `create_private_channel`. |
| `app.chat.channel.manage` | Controls `manage_public_channel_properties`, `manage_private_channel_properties`, `manage_public_channel_members`, `manage_private_channel_members`, `delete_public_channel`, and `delete_private_channel`. |

Team membership, private channel membership, and direct messages (DMs) remain managed inside Mattermost.

---

## Configuration (Environment Variables)

When deployed on Astrict, the platform automatically injects `ASTRICT_WORKLOAD_API_URL`, `ASTRICT_WORKLOAD_API_TOKEN`, and `ASTRICT_PROJECT_ID`.

| Variable | Default | Description |
| --- | --- | --- |
| `ASTRICT_AUTH_ENABLED` | `false` | Set to `true` to enable Astrict Forward Auth and disable native Mattermost auth/role management. |
| `ASTRICT_DEFAULT_TEAM` | `workspace` | URL slug of the default Mattermost team created on first login and joined automatically by all project members. |
| `ASTRICT_DEFAULT_TEAM_DISPLAY_NAME` | `Workspace` | Display name of the default team. |
| `ASTRICT_MEMBER_SYNC_INTERVAL_SECONDS` | `60` | Background polling interval for `GET /workload/v1/members`. Set to `0` to disable background sync (JIT only). |

---

## Known Limitations (Skipped in v1)

The following Mattermost capabilities are intentionally **out of scope for v1**:

1. **Unauthenticated incoming webhooks (`/hooks/*`) and slash commands are skipped.**
   - Because `chat` is deployed with `public: false`, Astrict Forward Auth protects all paths on the service. External tools (GitHub, Grafana, PagerDuty, etc.) posting to `/hooks/<id>` without an Astrict browser session will be rejected.
   - *Workaround if needed later:* add a second `public: true` reverse-proxy or service in `astrict.yaml` that forwards only `/hooks/*` to the internal `chat` service, or wait for per-path auth exclusions on Astrict (see below).
2. **Browser / PWA only (no native Mattermost mobile or desktop apps).**
   - Astrict Forward Auth uses browser session cookies. Official Mattermost iOS/Android/Desktop apps require OIDC or token-based login endpoints, which are disabled in this fork.
3. **Single-replica only (`max_replicas: 1`).**
   - Mattermost Team Edition does not support multi-node HA clustering (cluster gossip is an Enterprise feature and requires shared cache/state). Always pin `max_replicas: 1` in `astrict.yaml`.
4. **Ephemeral local plugin/config filesystem.**
   - Files uploaded by users are stored in the managed Astrict S3 bucket (`uploads`), and chat state is stored in managed PostgreSQL (`main`). However, runtime edits written to `/mattermost/config/config.json` or manually uploaded plugins in `/mattermost/plugins` live on ephemeral `writable:` mounts and do not survive pod restarts. Configure settings via environment variables (`MM_*`) in `astrict.yaml`.
5. **Channel & DM ACLs are not expressed in `access.yaml`.**
   - `access.yaml` controls who can enter the app and what global/system capabilities (`app.chat.*`) they hold. Private channel invites and DMs are still managed inside Mattermost.

---

## Missing Astrict Platform Features

To close the gaps above without workarounds, the following features are currently missing from the Astrict platform:

| Missing Astrict platform feature | What it would unlock for `astrict-mattermost` |
| --- | --- |
| **Per-path auth exclusions on a single service** (e.g., `public_paths: ["/hooks/*"]` in `astrict.yaml`) | Allow Mattermost incoming webhooks (`/hooks/*`) and slash-command callbacks on the same `public: false` service without deploying a second public proxy service. |
| **Outbound user & role change webhooks** from Astrict Identity to workloads | Instant user provisioning, role updates, and immediate WebSocket disconnection on project removal — eliminating the 30–60 second polling/cache window. |
| **Generic OIDC / OAuth 2.0 Identity Provider for customer apps** | Enable official Mattermost iOS, Android, and Desktop apps to sign in with Astrict accounts without cookie-only Forward Auth. |
| **Dynamic groups & per-resource ACLs in `access.yaml`** | Map Astrict groups directly to Mattermost Teams and Private Channels rather than managing channel membership inside Mattermost. |
| **Persistent Volumes (PVCs) and managed Redis** | Persist runtime-installed Mattermost plugins/config across pod restarts, and enable multi-replica clustering / distributed caching for higher availability. |
| **External public DNS for `registry.astrict.dev`** | Inside Astrict clusters, `registry.astrict.dev/astrict/*` resolves anonymously via the in-cluster Zot mirror. External `docker pull` / `docker push` currently uses `registry-dev.astrict.dev/astrict/*` until public DNS for `registry.astrict.dev` is pointed at Zot. |

---

## License

This repository is a fork of Mattermost Team Edition and is distributed under the **AGPLv3** license (see `LICENSE.txt`). It does not include or build any proprietary `enterprise/` components.
