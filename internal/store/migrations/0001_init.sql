-- Schema of any-agents-matrix-connector. Every table names its writer in its comment. Queue tables
-- change status only through updates that check the status they expect.

-- +goose Up

CREATE TABLE sync_state (
    id           smallint PRIMARY KEY CHECK (id = 1),
    next_batch   text NULL,
    filter_id    text NULL,
    user_id      text NULL,
    device_id    text NULL,
    last_sync_at timestamptz NULL,
    updated_at   timestamptz NOT NULL DEFAULT now()
);
INSERT INTO sync_state (id) VALUES (1);

CREATE TABLE rooms (
    room_id         text PRIMARY KEY,
    kind            text NULL CHECK (kind IN ('dm', 'group', 'matrix', 'infrastructure')),
    name            text NULL,
    alias           text NULL,
    encrypted       boolean NOT NULL DEFAULT false,
    message_request boolean NOT NULL DEFAULT false,
    membership      text NOT NULL CHECK (membership IN ('invite', 'join', 'leave')),
    inviter         text NULL,
    member_count    int NOT NULL DEFAULT 0,
    discovered_at   timestamptz NOT NULL DEFAULT now(),
    joined_at       timestamptz NULL,
    last_event_at   timestamptz NULL,
    updated_at      timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE users (
    user_id       text PRIMARY KEY,
    display_name  text NULL,
    facebook_id   text NULL,
    first_seen_at timestamptz NOT NULL DEFAULT now(),
    last_seen_at  timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX users_facebook_id_idx ON users (facebook_id);

CREATE TABLE room_members (
    room_id      text NOT NULL REFERENCES rooms (room_id) ON DELETE CASCADE,
    user_id      text NOT NULL REFERENCES users (user_id) ON DELETE CASCADE,
    membership   text NOT NULL,
    display_name text NULL,
    updated_at   timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (room_id, user_id)
);

-- A display name is chosen by the sender, so it can deny but never allow.
CREATE TABLE access_rules (
    id         bigserial PRIMARY KEY,
    list       text NOT NULL CHECK (list IN ('allow', 'deny')),
    kind       text NOT NULL CHECK (kind IN ('user', 'facebook', 'room', 'alias', 'display_name')),
    value      text NOT NULL CHECK (length(value) BETWEEN 1 AND 255),
    note       text NULL,
    preamble   text NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (list, kind, value),
    CHECK (NOT (list = 'allow' AND kind = 'display_name'))
);

-- agent is namespace/name; null means settings.default_agent.
CREATE TABLE room_settings (
    room_id               text PRIMARY KEY,
    agent                 text NULL,
    trigger               text NULL CHECK (trigger IN ('all', 'mention')),
    agents_may_initiate   boolean NOT NULL DEFAULT false,
    agents_may_send_files boolean NOT NULL DEFAULT false,
    anonymize_names       boolean NOT NULL DEFAULT false,
    agent_aliases         text[] NOT NULL DEFAULT '{}',
    paused                boolean NOT NULL DEFAULT false,
    updated_at            timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE settings (
    id            smallint PRIMARY KEY CHECK (id = 1),
    default_agent text NULL,
    preamble      text NULL,
    updated_at    timestamptz NOT NULL DEFAULT now()
);
INSERT INTO settings (id) VALUES (1);

CREATE TABLE agent_permissions (
    agent             text PRIMARY KEY,
    may_request_rooms boolean NOT NULL DEFAULT false
);

-- raw is the event as received. It holds the text, so a row whose body is withheld or redacted
-- may not keep it. rule_id has no foreign key: a deleted rule just stops giving its preamble.
CREATE TABLE inbound (
    id                bigserial PRIMARY KEY,
    event_id          text NOT NULL UNIQUE,
    room_id           text NOT NULL,
    sender            text NOT NULL,
    sender_name       text NULL,
    body              text NULL,
    mentioned         boolean NOT NULL DEFAULT false,
    origin_ts         timestamptz NULL,
    received_at       timestamptz NOT NULL DEFAULT now(),
    status            text NOT NULL CHECK (status IN ('new', 'in-progress', 'handled', 'ignored', 'failed')),
    reason            text NULL,
    run_id            bigint NULL,
    rule_id           bigint NULL,
    media_kind        text NULL CHECK (media_kind IN ('image', 'video', 'audio', 'file', 'sticker')),
    media_url         text NULL,
    media_mime        text NULL,
    media_size        bigint NULL,
    media_name        text NULL,
    media_w           int NULL,
    media_h           int NULL,
    media_status      text NULL CHECK (media_status IN ('attached', 'not_attached')),
    media_reason      text NULL,
    reply_to_event_id text NULL,
    source            text NOT NULL DEFAULT 'sync' CHECK (source IN ('sync', 'history')),
    edited_at         timestamptz NULL,
    redacted          boolean NOT NULL DEFAULT false,
    raw               jsonb NULL,
    CONSTRAINT inbound_raw_check CHECK (raw IS NULL OR body IS NOT NULL)
);
CREATE INDEX inbound_new_idx ON inbound (room_id, id) WHERE status = 'new';
CREATE INDEX inbound_room_idx ON inbound (room_id, id);
CREATE INDEX inbound_room_at_idx ON inbound (room_id, (COALESCE(origin_ts, received_at)), id);

-- request_id and message_id are fixed when the run is opened: a step that is repeated after a
-- crash uses them again, so kagent starts nothing twice.
CREATE TABLE runs (
    id            bigserial PRIMARY KEY,
    room_id       text NOT NULL,
    agent         text NOT NULL,
    kind          text NOT NULL CHECK (kind IN ('first', 'follow')),
    status        text NOT NULL CHECK (status IN ('starting', 'running', 'waiting', 'done', 'failed')),
    reason        text NULL,
    session_id    uuid NULL,
    request_id    uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    message_id    uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    prompt        text NULL,
    task_id       text NULL,
    accepted_at   timestamptz NULL,
    receipt_sent  boolean NOT NULL DEFAULT false,
    deadline_at   timestamptz NULL,
    waiting_since timestamptz NULL,
    started_at    timestamptz NOT NULL DEFAULT now(),
    finished_at   timestamptz NULL
);
CREATE UNIQUE INDEX runs_open_room_idx ON runs (room_id) WHERE status IN ('starting', 'running', 'waiting');
CREATE INDEX runs_room_idx ON runs (room_id, id);
CREATE INDEX runs_session_room_idx ON runs (session_id, room_id);

-- One row per ask of a task. payload holds its questions, answers those given so far and
-- next_index the question that is posted or comes next.
CREATE TABLE questions (
    id          bigserial PRIMARY KEY,
    run_id      bigint NOT NULL REFERENCES runs (id) ON DELETE CASCADE,
    ask_id      text NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('question', 'approval')),
    payload     jsonb NOT NULL,
    answers     jsonb NOT NULL DEFAULT '[]',
    next_index  int NOT NULL DEFAULT 0,
    status      text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'answered', 'closed')),
    message_id  uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    posted_at   timestamptz NULL,
    answered_at timestamptz NULL,
    UNIQUE (run_id, ask_id)
);

-- A binding is active while released_at is null: at most one per room and one per session. A
-- row without a session reserves the room for a first run.
CREATE TABLE bindings (
    id             bigserial PRIMARY KEY,
    room_id        text NOT NULL,
    session_id     uuid NULL,
    agent          text NULL,
    origin         text NOT NULL CHECK (origin IN ('inbound', 'agent')),
    run_id         bigint NULL,
    send_id        bigint NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    released_at    timestamptz NULL,
    release_reason text NULL,
    CONSTRAINT bindings_inbound_check CHECK (origin <> 'inbound' OR run_id IS NOT NULL),
    CONSTRAINT bindings_agent_check CHECK (origin <> 'agent' OR (session_id IS NOT NULL AND send_id IS NOT NULL))
);
CREATE UNIQUE INDEX bindings_active_room_idx ON bindings (room_id) WHERE released_at IS NULL;
CREATE UNIQUE INDEX bindings_active_session_idx ON bindings (session_id)
    WHERE released_at IS NULL AND session_id IS NOT NULL;

CREATE TABLE outbound (
    id            bigserial PRIMARY KEY,
    room_id       text NOT NULL,
    run_id        bigint NULL,
    send_id       bigint NULL,
    kind          text NOT NULL CHECK (kind IN ('error', 'question', 'agent', 'reaction', 'notice')),
    event_type    text NOT NULL DEFAULT 'm.room.message',
    body          text NOT NULL,
    relates_to    jsonb NULL,
    file_position smallint NULL,
    txn_id        text NOT NULL UNIQUE,
    event_id      text NULL,
    status        text NOT NULL CHECK (status IN ('pending', 'sent', 'failed')),
    reason        text NULL,
    created_at    timestamptz NOT NULL DEFAULT now(),
    first_try_at  timestamptz NULL,
    sent_at       timestamptz NULL
);
CREATE INDEX outbound_pending_idx ON outbound (id) WHERE status = 'pending';
CREATE INDEX outbound_room_created_idx ON outbound (room_id, created_at, id);
CREATE INDEX outbound_event_idx ON outbound (event_id) WHERE event_id IS NOT NULL;

CREATE TABLE sends (
    id           bigserial PRIMARY KEY,
    session_id   uuid NOT NULL,
    agent        text NULL,
    kind         text NOT NULL CHECK (kind IN ('message', 'reaction')),
    room_id      text NOT NULL,
    text         text NULL,
    key          text NULL,
    reply_to     text NULL,
    ref_event_id text NULL,
    event_id     text NULL,
    status       text NOT NULL CHECK (status IN ('queued', 'sending', 'sent', 'failed', 'refused')),
    reason       text NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    claimed_at   timestamptz NULL,
    sent_at      timestamptz NULL
);
CREATE INDEX sends_queued_idx ON sends (id) WHERE status = 'queued';
CREATE INDEX sends_session_created_idx ON sends (session_id, created_at);
CREATE INDEX sends_room_status_idx ON sends (room_id, status);
CREATE INDEX sends_room_created_idx ON sends (room_id, created_at, id);

-- upload_id has no foreign key: used uploads are deleted before their send.
CREATE TABLE send_files (
    send_id     bigint NOT NULL REFERENCES sends (id) ON DELETE CASCADE,
    position    smallint NOT NULL,
    upload_id   uuid NOT NULL,
    name        text NOT NULL,
    mime        text NOT NULL,
    msgtype     text NOT NULL CHECK (msgtype IN ('m.image', 'm.video', 'm.audio', 'm.file')),
    size        bigint NOT NULL,
    sha256      text NOT NULL,
    w           int NULL,
    h           int NULL,
    data        bytea NULL,
    content_uri text NULL,
    PRIMARY KEY (send_id, position)
);

-- One-time addresses: only the SHA-256 of the token is stored.
CREATE TABLE uploads (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_sha256 bytea NOT NULL UNIQUE,
    session_id   uuid NOT NULL,
    room_id      text NOT NULL,
    name         text NOT NULL,
    status       text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'stored', 'used')),
    mime         text NULL,
    size         bigint NULL,
    sha256       text NULL,
    w            int NULL,
    h            int NULL,
    data         bytea NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);
CREATE INDEX uploads_expires_idx ON uploads (expires_at);

CREATE TABLE downloads (
    id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    token_sha256 bytea NOT NULL UNIQUE,
    session_id   uuid NOT NULL,
    room_id      text NOT NULL,
    name         text NOT NULL,
    mime         text NOT NULL,
    size         bigint NOT NULL,
    sha256       text NOT NULL,
    data         bytea NULL,
    status       text NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'used')),
    created_at   timestamptz NOT NULL DEFAULT now(),
    expires_at   timestamptz NOT NULL
);
CREATE INDEX downloads_expires_idx ON downloads (expires_at);

CREATE TABLE attachment_fetches (
    id         bigserial PRIMARY KEY,
    room_id    text NOT NULL,
    inbound_id bigint NOT NULL,
    session_id uuid NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX attachment_fetches_room_created_idx ON attachment_fetches (room_id, created_at);

CREATE TABLE history_crawls (
    id         bigserial PRIMARY KEY,
    room_id    text NOT NULL UNIQUE,
    status     text NOT NULL CHECK (status IN ('queued', 'crawling', 'done', 'failed')),
    reason     text NULL,
    token      text NULL,
    events     int NOT NULL DEFAULT 0,
    inserted   int NOT NULL DEFAULT 0,
    not_before timestamptz NULL,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    done_at    timestamptz NULL
);

-- creating is stored before the first call that can make a room, so a crash never makes a second one.
CREATE TABLE room_requests (
    id           bigserial PRIMARY KEY,
    action       text NOT NULL CHECK (action IN ('open', 'invite', 'accept')),
    target_kind  text NULL CHECK (target_kind IN ('matrix', 'facebook', 'name')),
    target       text NULL,
    display_name text NULL,
    room_id      text NULL,
    candidates   jsonb NULL,
    session_id   uuid NULL,
    agent        text NULL,
    status       text NOT NULL CHECK (status IN
                     ('resolving', 'candidates', 'pending_confirmation', 'confirmed', 'creating',
                      'working', 'done', 'failed', 'rejected')),
    reason       text NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    decided_by   text NULL,
    decided_at   timestamptz NULL,
    done_at      timestamptz NULL
);
CREATE INDEX room_requests_work_idx ON room_requests (id) WHERE status IN ('resolving', 'confirmed');
CREATE INDEX room_requests_room_idx ON room_requests (room_id);
CREATE INDEX room_requests_created_idx ON room_requests (created_at);

CREATE TABLE room_note_sections (
    room_id    text NOT NULL,
    section    text NOT NULL CHECK (section IN
                   ('preferences', 'requests', 'work-in-progress', 'provided-information',
                    'repeatable-workflows')),
    body       text NOT NULL,
    version    int NOT NULL CHECK (version >= 1),
    updated_at timestamptz NOT NULL DEFAULT now(),
    updated_by text NULL,
    PRIMARY KEY (room_id, section)
);

COMMENT ON TABLE sync_state IS 'writer: matrix sync';
COMMENT ON TABLE rooms IS 'writer: matrix sync';
COMMENT ON TABLE users IS 'writer: matrix sync';
COMMENT ON TABLE room_members IS 'writer: matrix sync';
COMMENT ON TABLE access_rules IS 'writer: page and room commands';
COMMENT ON TABLE room_settings IS 'writer: page and room commands';
COMMENT ON TABLE settings IS 'writer: page';
COMMENT ON TABLE agent_permissions IS 'writer: page';
COMMENT ON TABLE inbound IS
    'queue: inserted by matrix sync and history crawler, edits and redactions by matrix sync, status by turn engine and room commands';
COMMENT ON TABLE runs IS 'writer: turn engine';
COMMENT ON TABLE questions IS 'writer: turn engine';
COMMENT ON TABLE bindings IS 'writer: turn engine, chat tools (first send) and page (new conversation)';
COMMENT ON TABLE outbound IS 'queue: inserted by turn engine, chat tools and room requests, transitions by outbox';
COMMENT ON TABLE sends IS 'queue: inserted by chat tools, transitions by outbox';
COMMENT ON TABLE send_files IS 'queue: inserted by chat tools with their send, upload and clear by outbox';
COMMENT ON TABLE uploads IS 'writer: files';
COMMENT ON TABLE downloads IS 'writer: files';
COMMENT ON TABLE attachment_fetches IS 'writer: files';
COMMENT ON TABLE history_crawls IS 'queue: inserted and transitioned by history crawler';
COMMENT ON TABLE room_requests IS 'queue: inserted by chat tools, confirmed or rejected on the page, resolved and executed by the request worker';
COMMENT ON TABLE room_note_sections IS 'writer: chat tools and room commands';
