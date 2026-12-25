-- Studio Users Database Schema
-- This schema is for studio-level authentication (login/registration)
-- NOT for per-project permissions (those are in internal/repository/schema.sql)

CREATE TABLE IF NOT EXISTS role (
    id TEXT PRIMARY KEY NOT NULL,
    mtime INTEGER NOT NULL DEFAULT 0,
    name TEXT NOT NULL UNIQUE COLLATE NOCASE
);

CREATE TABLE IF NOT EXISTS user (
    id TEXT PRIMARY KEY,
    mtime INTEGER NOT NULL DEFAULT 0,
    first_name TEXT NOT NULL,
    last_name TEXT NOT NULL,
    username TEXT NOT NULL UNIQUE COLLATE NOCASE,
    email TEXT NOT NULL UNIQUE COLLATE NOCASE,
    password TEXT NOT NULL,
    last_presence DATETIME DEFAULT CURRENT_TIMESTAMP,
    login_failed_attempts INTEGER NOT NULL DEFAULT 0,
    last_login_failed DATETIME DEFAULT NULL,
    totp_enabled BOOLEAN NOT NULL DEFAULT 0,
    totp_secret TEXT DEFAULT NULL,
    email_otp_enabled BOOLEAN NOT NULL DEFAULT 0,
    email_otp_secret TEXT DEFAULT NULL,
    photo BLOB,
    has_avatar BOOLEAN NOT NULL DEFAULT 0,
    added_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP,
    active BOOLEAN DEFAULT 1,
    is_deleted BOOLEAN DEFAULT 0,
    has_local_password BOOLEAN NOT NULL DEFAULT 1,
    role_id TEXT REFERENCES role(id)
);

CREATE INDEX IF NOT EXISTS idx_user_email ON user(email);
CREATE INDEX IF NOT EXISTS idx_user_username ON user(username);

CREATE TABLE IF NOT EXISTS api_token (
    id TEXT PRIMARY KEY NOT NULL,
    token_hash TEXT UNIQUE NOT NULL,
    user_id TEXT NOT NULL REFERENCES user(id),
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS studio_project_user (
    project_name TEXT NOT NULL COLLATE NOCASE,
    user_id TEXT NOT NULL REFERENCES user(id) ON DELETE CASCADE,
    added_at INTEGER NOT NULL,
    PRIMARY KEY (project_name, user_id)
);

CREATE TABLE IF NOT EXISTS studio_project (
    id TEXT PRIMARY KEY NOT NULL,
    project_name TEXT NOT NULL COLLATE NOCASE UNIQUE,
    version TEXT NOT NULL DEFAULT '',
    icon TEXT NOT NULL DEFAULT '',
    preview_id TEXT NOT NULL DEFAULT '',
    is_closed INTEGER NOT NULL DEFAULT 0,
    sync_token TEXT NOT NULL DEFAULT '',
    storage_mode TEXT NOT NULL DEFAULT '',
    file_mtime INTEGER NOT NULL DEFAULT 0,
    updated_at INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_studio_project_user_user_id ON studio_project_user(user_id);

-- External integration configuration (Kitsu, etc.) for this studio.
-- Single-tenant: studio_id is always '' here; column kept for schema parity.
CREATE TABLE IF NOT EXISTS studio_integration_config (
    id TEXT PRIMARY KEY NOT NULL,
    studio_id TEXT NOT NULL DEFAULT '',
    integration_id TEXT NOT NULL,
    api_url TEXT NOT NULL,
    encrypted_credentials TEXT NOT NULL,
    enabled INTEGER NOT NULL DEFAULT 1,
    last_validated_at INTEGER,
    last_error TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    UNIQUE (studio_id, integration_id)
);
CREATE INDEX IF NOT EXISTS idx_studio_integration_config_studio ON studio_integration_config(studio_id);

CREATE TABLE IF NOT EXISTS auth_provider (
    id TEXT PRIMARY KEY NOT NULL,
    slug TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name TEXT NOT NULL,
    issuer_url TEXT NOT NULL,
    client_id TEXT NOT NULL,
    encrypted_client_secret TEXT NOT NULL,
    scopes TEXT NOT NULL DEFAULT 'openid email profile',
    enabled BOOLEAN NOT NULL DEFAULT 0,
    provisioning_mode TEXT NOT NULL DEFAULT 'invitation_only',
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS external_identity (
    id TEXT PRIMARY KEY NOT NULL,
    provider_id TEXT NOT NULL REFERENCES auth_provider(id) ON DELETE CASCADE,
    issuer TEXT NOT NULL,
    subject TEXT NOT NULL,
    user_id TEXT NOT NULL REFERENCES user(id) ON DELETE CASCADE,
    email TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    last_login_at INTEGER NOT NULL,
    UNIQUE (issuer, subject),
    UNIQUE (provider_id, user_id)
);

CREATE TABLE IF NOT EXISTS studio_auth_policy (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    local_login_enabled BOOLEAN NOT NULL DEFAULT 1,
    registration_enabled BOOLEAN NOT NULL DEFAULT 1,
    default_provider_id TEXT REFERENCES auth_provider(id) ON DELETE SET NULL
);

INSERT OR IGNORE INTO studio_auth_policy (id) VALUES (1);

CREATE TABLE IF NOT EXISTS studio_invitation (
    id TEXT PRIMARY KEY NOT NULL,
    email TEXT NOT NULL COLLATE NOCASE,
    role_id TEXT NOT NULL REFERENCES role(id),
    token_hash TEXT NOT NULL UNIQUE,
    invited_by TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    accepted_at INTEGER,
    revoked_at INTEGER,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_studio_invitation_email ON studio_invitation(email);

CREATE TABLE IF NOT EXISTS password_reset_token (
    id TEXT PRIMARY KEY NOT NULL,
    user_id TEXT NOT NULL REFERENCES user(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    created_by TEXT NOT NULL DEFAULT '',
    expires_at INTEGER NOT NULL,
    used_at INTEGER,
    created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_password_reset_token_user ON password_reset_token(user_id);

CREATE TABLE IF NOT EXISTS studio_mail_config (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    enabled BOOLEAN NOT NULL DEFAULT 0,
    host TEXT NOT NULL DEFAULT '',
    port INTEGER NOT NULL DEFAULT 587,
    tls_mode TEXT NOT NULL DEFAULT 'starttls',
    username TEXT NOT NULL DEFAULT '',
    encrypted_password TEXT NOT NULL DEFAULT '',
    from_email TEXT NOT NULL DEFAULT '',
    from_name TEXT NOT NULL DEFAULT '',
    updated_at INTEGER NOT NULL DEFAULT 0
);

INSERT OR IGNORE INTO studio_mail_config (id) VALUES (1);

CREATE TABLE IF NOT EXISTS user_activity (
    id TEXT PRIMARY KEY NOT NULL,
    type TEXT NOT NULL,
    studio_id TEXT NOT NULL DEFAULT '',
    studio_name TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    project_name TEXT NOT NULL DEFAULT '',
    asset_id TEXT NOT NULL DEFAULT '',
    checkpoint_id TEXT NOT NULL DEFAULT '',
    actor_id TEXT NOT NULL,
    actor_name TEXT NOT NULL DEFAULT '',
    summary TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_user_activity_actor_created ON user_activity (actor_id, created_at);
CREATE INDEX IF NOT EXISTS idx_user_activity_studio_created ON user_activity (studio_id, created_at);

CREATE TABLE IF NOT EXISTS user_notification (
    id TEXT PRIMARY KEY NOT NULL,
    user_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    action_url TEXT NOT NULL DEFAULT '',
    read_at TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_user_notification_user_created ON user_notification (user_id, created_at);

CREATE TABLE IF NOT EXISTS user_contribution_daily (
    user_id TEXT NOT NULL,
    studio_id TEXT NOT NULL DEFAULT '',
    project_id TEXT NOT NULL DEFAULT '',
    day TEXT NOT NULL,
    count INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (user_id, studio_id, project_id, day)
);

CREATE INDEX IF NOT EXISTS idx_user_contribution_daily_user_day ON user_contribution_daily (user_id, day);

CREATE TABLE IF NOT EXISTS user_notification_channel (
    user_id TEXT NOT NULL,
    channel TEXT NOT NULL,
    external_handle TEXT NOT NULL DEFAULT '',
    verified BOOLEAN NOT NULL DEFAULT FALSE,
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    event_mask TEXT NOT NULL DEFAULT 'all',
    verification_code TEXT NOT NULL DEFAULT '',
    verification_expires_at TEXT NOT NULL DEFAULT '',
    updated_at TEXT NOT NULL,
    PRIMARY KEY (user_id, channel)
);

CREATE TABLE IF NOT EXISTS asset_subscription (
    project_id TEXT NOT NULL,
    asset_id TEXT NOT NULL,
    user_id TEXT NOT NULL,
    muted BOOLEAN NOT NULL DEFAULT FALSE,
    created_at TEXT NOT NULL,
    PRIMARY KEY (project_id, asset_id, user_id)
);

CREATE TABLE IF NOT EXISTS config (
    name TEXT PRIMARY KEY NOT NULL COLLATE NOCASE,
    value CLOB,
    mtime INTEGER NOT NULL,
    CHECK( typeof(name)='text' AND length(name)>=1)
);
