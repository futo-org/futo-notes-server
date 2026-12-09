-- Agent pairing; see postgres 012_agent_pairing. SQLite cannot add a column
-- whose default is an expression, so sessions is rebuilt with the new
-- columns. Nothing references sessions yet.
create table sessions_new (
    id TEXT primary key,
    user_id TEXT not null references users (id) on delete cascade,
    access_token_hash BLOB not null unique,
    expires_at TEXT not null,
    kind TEXT not null default 'device',
    access TEXT not null default 'full',
    device_name TEXT,
    device_id TEXT,
    created_at TEXT not null default (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    last_used_at TEXT not null default (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    ip TEXT,
    user_agent TEXT not null default '',
    authenticated_at TEXT not null default (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    collection_id TEXT references collections (id) on delete cascade,
    constraint sessions_kind_check check (kind in ('device', 'agent')),
    constraint sessions_access_check check (access in ('full', 'read', 'write'))
);
insert into sessions_new (id, user_id, access_token_hash, expires_at)
    select id, user_id, access_token_hash, expires_at from sessions;
drop table sessions;
alter table sessions_new rename to sessions;
create index idx_sessions_token_hash on sessions (access_token_hash);
create index idx_sessions_user on sessions (user_id);
create index idx_sessions_expires_at on sessions (expires_at);
create index idx_sessions_collection on sessions (collection_id);

create table invites (
    id TEXT primary key,
    user_id TEXT not null references users (id) on delete cascade,
    collection_id TEXT not null references collections (id) on delete cascade,
    token_hash BLOB not null unique,
    access TEXT not null,
    sealed_key TEXT not null,
    created_at TEXT not null,
    expires_at TEXT not null,
    used_at TEXT,
    cancelled_at TEXT,
    session_id TEXT references sessions (id) on delete set null,
    constraint invites_access_check check (access in ('read', 'write'))
);
create index idx_invites_user on invites (user_id, created_at);
