-- Agent pairing: a session is a signed-in device or a paired agent, with the
-- access it was granted, and the device list shows where and when each one
-- connected. These are every server's session columns, hosted included:
-- authenticated_at is when a hosted user last proved who they are to the
-- identity provider (account deletion needs it recent); self-hosted leaves the
-- default. collection_id is the one collection an agent session may reach,
-- and deleting that collection ends the session; a device session has none.
-- Added only if missing, for a database that ran an earlier hosted 001, which
-- created some of them.
alter table sessions
    add column if not exists kind text not null default 'device',
    add column if not exists access text not null default 'full',
    add column if not exists device_name text,
    add column if not exists device_id text,
    add column if not exists created_at timestamptz not null default now(),
    add column if not exists last_used_at timestamptz not null default now(),
    add column if not exists ip text,
    add column if not exists user_agent text not null default '',
    add column if not exists authenticated_at timestamptz not null default now(),
    add column if not exists collection_id uuid references collections (id) on delete cascade;

create index if not exists idx_sessions_user on sessions (user_id);
create index if not exists idx_sessions_expires_at on sessions (expires_at);
create index if not exists idx_sessions_collection on sessions (collection_id);

alter table sessions
    add constraint sessions_kind_check check (kind in ('device', 'agent')),
    add constraint sessions_access_check check (access in ('full', 'read', 'write'));

-- A one-time invite that pairs an agent with the user's vault. Only the
-- SHA-256 of its token is stored; sealed_key is the vault key sealed with a
-- secret the server never sees.
create table if not exists invites (
    id uuid primary key,
    user_id uuid not null references users (id) on delete cascade,
    collection_id uuid not null references collections (id) on delete cascade,
    token_hash bytea not null unique,
    access text not null,
    sealed_key text not null,
    created_at timestamptz not null default now(),
    expires_at timestamptz not null,
    used_at timestamptz,
    cancelled_at timestamptz,
    session_id uuid references sessions (id) on delete set null,
    constraint invites_access_check check (access in ('read', 'write'))
);

create index if not exists idx_invites_user on invites (user_id, created_at);
