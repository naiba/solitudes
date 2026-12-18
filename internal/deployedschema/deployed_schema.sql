-- Schema from initializeDatabase at 884e540, without schema qualifiers
-- so each test can restore it into its own PostgreSQL schema.

CREATE TABLE accounts (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    email text NOT NULL,
    nickname text NOT NULL,
    bio text,
    directory_hidden boolean DEFAULT false NOT NULL,
    password_hash text,
    role text DEFAULT 'user'::text NOT NULL,
    email_verified_at timestamp with time zone,
    disabled_at timestamp with time zone,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    CONSTRAINT accounts_role_valid CHECK ((role = ANY (ARRAY['admin'::text, 'editor'::text, 'user'::text])))
);

CREATE TABLE article_histories (
    article_id uuid NOT NULL,
    editor_id uuid,
    updated_by_id uuid,
    version bigint NOT NULL,
    title text,
    "desc" text,
    content text,
    created_at timestamp with time zone,
    updated_at timestamp with time zone
);

CREATE TABLE articles (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    author_id uuid,
    updated_by_id uuid,
    created_at timestamp with time zone,
    updated_at timestamp with time zone,
    slug text NOT NULL,
    title text,
    content text,
    template_id smallint,
    is_book boolean,
    tags character varying(255)[],
    read_num bigint DEFAULT 0,
    comment_num bigint DEFAULT 0,
    version bigint DEFAULT 1,
    book_refer uuid,
    visibility character varying(16) DEFAULT 'public'::character varying NOT NULL,
    disable_comment boolean,
    CONSTRAINT articles_visibility_valid CHECK (((visibility)::text = ANY ((ARRAY['public'::character varying, 'members'::character varying, 'editors'::character varying, 'private'::character varying])::text[])))
);

CREATE TABLE audit_events (
    id character varying(36) NOT NULL,
    created_at timestamp with time zone NOT NULL,
    action character varying(64) NOT NULL,
    outcome character varying(16) NOT NULL,
    actor_id character varying(64),
    client_id character varying(64),
    target_id character varying(64),
    request_id character varying(36),
    auth_request_id character varying(64),
    method character varying(16),
    route character varying(128),
    status bigint,
    ip character varying(64),
    reason character varying(64),
    details character varying(256)
);

CREATE TABLE comments (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    created_at timestamp with time zone,
    reply_to uuid,
    nickname text,
    content text,
    website text,
    version bigint,
    email text,
    account_id uuid,
    ip text,
    user_agent text,
    is_spam boolean DEFAULT false NOT NULL,
    email_read_status character varying(20) DEFAULT NULL::character varying,
    email_tracking_token character varying(255) DEFAULT NULL::character varying,
    article_id uuid
);

CREATE TABLE database_migrations (
    name text NOT NULL,
    completed_at timestamp with time zone NOT NULL
);

CREATE TABLE email_actions (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    account_id uuid NOT NULL,
    token_hash character varying(64) NOT NULL,
    purpose text NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    used_at timestamp with time zone,
    created_at timestamp with time zone
);

CREATE TABLE external_identities (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    account_id uuid NOT NULL,
    provider text NOT NULL,
    subject text NOT NULL
);

CREATE TABLE feed_visits (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    ip text,
    created_at timestamp with time zone
);

CREATE TABLE login_sessions (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    account_id uuid NOT NULL,
    token_hash character varying(64) NOT NULL,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone
);

CREATE TABLE login_summaries (
    action character varying(64) NOT NULL,
    client_id character varying(64) NOT NULL,
    actor_id character varying(64) NOT NULL,
    login_count bigint NOT NULL,
    last_login_at timestamp with time zone NOT NULL,
    CONSTRAINT login_summary_count CHECK ((login_count > 0))
);

CREATE TABLE o_auth_attempts (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    state_hash character varying(64) NOT NULL,
    provider text NOT NULL,
    verifier text NOT NULL,
    nonce text NOT NULL,
    account_id uuid,
    return_to text,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone
);

CREATE TABLE o_id_c_access_tokens (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    client_id text NOT NULL,
    account_id uuid NOT NULL,
    scopes text,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone
);

CREATE TABLE o_id_c_auth_requests (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    client_id text NOT NULL,
    account_id uuid,
    request_json bytea NOT NULL,
    code_hash text,
    code_used_at timestamp with time zone,
    approved boolean,
    auth_time timestamp with time zone,
    expires_at timestamp with time zone NOT NULL,
    created_at timestamp with time zone
);

CREATE TABLE o_id_c_clients (
    id text NOT NULL,
    owner_id uuid,
    name text NOT NULL,
    description character varying(300),
    homepage_url character varying(2048),
    secret_hash text,
    public boolean,
    redirect_uris_json text NOT NULL,
    post_logout_uris_json text,
    disabled_at timestamp with time zone,
    created_at timestamp with time zone
);

CREATE TABLE o_id_c_consents (
    account_id uuid NOT NULL,
    client_id text NOT NULL,
    scopes text NOT NULL,
    created_at timestamp with time zone,
    updated_at timestamp with time zone
);

CREATE TABLE o_id_c_crypto_keys (
    id text NOT NULL,
    key bytea NOT NULL
);

CREATE TABLE o_id_c_refresh_tokens (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    token_hash character varying(64) NOT NULL,
    client_id text NOT NULL,
    account_id uuid NOT NULL,
    access_id uuid,
    scopes text,
    auth_time timestamp with time zone,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE o_id_c_signing_keys (
    id text NOT NULL,
    key_der bytea NOT NULL,
    active boolean,
    created_at timestamp with time zone
);

CREATE TABLE passkey_ceremonies (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    account_id uuid NOT NULL,
    cookie_hash character varying(64) NOT NULL,
    purpose text NOT NULL,
    session_json bytea NOT NULL,
    expires_at timestamp with time zone NOT NULL
);

CREATE TABLE passkeys (
    id uuid DEFAULT uuid_generate_v4() NOT NULL,
    account_id uuid NOT NULL,
    credential_id bytea NOT NULL,
    public_key bytea NOT NULL,
    aa_guid bytea,
    sign_count bigint,
    user_present boolean,
    user_verified boolean,
    backup_eligible boolean,
    backup_state boolean,
    attestation_type text,
    name text,
    created_at timestamp with time zone,
    updated_at timestamp with time zone
);

CREATE TABLE redirect_rules (
    id bigint NOT NULL,
    source_path character varying(2048) NOT NULL,
    target_path text DEFAULT ''::text NOT NULL,
    article_id uuid,
    created_at timestamp with time zone,
    updated_at timestamp with time zone
);

CREATE SEQUENCE redirect_rules_id_seq
    START WITH 1
    INCREMENT BY 1
    NO MINVALUE
    NO MAXVALUE
    CACHE 1;

ALTER SEQUENCE redirect_rules_id_seq OWNED BY redirect_rules.id;

ALTER TABLE ONLY redirect_rules ALTER COLUMN id SET DEFAULT nextval('redirect_rules_id_seq'::regclass);

ALTER TABLE ONLY accounts
    ADD CONSTRAINT accounts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY articles
    ADD CONSTRAINT articles_pkey PRIMARY KEY (id);

ALTER TABLE ONLY audit_events
    ADD CONSTRAINT audit_events_pkey PRIMARY KEY (id);

ALTER TABLE ONLY comments
    ADD CONSTRAINT comments_pkey PRIMARY KEY (id);

ALTER TABLE ONLY database_migrations
    ADD CONSTRAINT database_migrations_pkey PRIMARY KEY (name);

ALTER TABLE ONLY email_actions
    ADD CONSTRAINT email_actions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY external_identities
    ADD CONSTRAINT external_identities_pkey PRIMARY KEY (id);

ALTER TABLE ONLY feed_visits
    ADD CONSTRAINT feed_visits_pkey PRIMARY KEY (id);

ALTER TABLE ONLY login_sessions
    ADD CONSTRAINT login_sessions_pkey PRIMARY KEY (id);

ALTER TABLE ONLY login_summaries
    ADD CONSTRAINT login_summaries_pkey PRIMARY KEY (action, client_id, actor_id);

ALTER TABLE ONLY o_auth_attempts
    ADD CONSTRAINT o_auth_attempts_pkey PRIMARY KEY (id);

ALTER TABLE ONLY o_id_c_access_tokens
    ADD CONSTRAINT o_id_c_access_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY o_id_c_auth_requests
    ADD CONSTRAINT o_id_c_auth_requests_pkey PRIMARY KEY (id);

ALTER TABLE ONLY o_id_c_clients
    ADD CONSTRAINT o_id_c_clients_pkey PRIMARY KEY (id);

ALTER TABLE ONLY o_id_c_consents
    ADD CONSTRAINT o_id_c_consents_pkey PRIMARY KEY (account_id, client_id);

ALTER TABLE ONLY o_id_c_crypto_keys
    ADD CONSTRAINT o_id_c_crypto_keys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY o_id_c_refresh_tokens
    ADD CONSTRAINT o_id_c_refresh_tokens_pkey PRIMARY KEY (id);

ALTER TABLE ONLY o_id_c_signing_keys
    ADD CONSTRAINT o_id_c_signing_keys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY passkey_ceremonies
    ADD CONSTRAINT passkey_ceremonies_pkey PRIMARY KEY (id);

ALTER TABLE ONLY passkeys
    ADD CONSTRAINT passkeys_pkey PRIMARY KEY (id);

ALTER TABLE ONLY redirect_rules
    ADD CONSTRAINT redirect_rules_pkey PRIMARY KEY (id);

CREATE UNIQUE INDEX identity_provider_subject ON external_identities USING btree (provider, subject);

CREATE UNIQUE INDEX idx_accounts_email ON accounts USING btree (email);

CREATE INDEX idx_accounts_page ON accounts USING btree (created_at DESC, id DESC);

CREATE INDEX idx_article_histories_editor_id ON article_histories USING btree (editor_id);

CREATE UNIQUE INDEX idx_article_history_version ON article_histories USING btree (article_id, version);

CREATE INDEX idx_articles_author_page ON articles USING btree (author_id, created_at DESC, id DESC);

CREATE INDEX idx_articles_book_refer ON articles USING btree (book_refer);

CREATE INDEX idx_articles_page ON articles USING btree (created_at DESC, id DESC);

CREATE UNIQUE INDEX idx_articles_slug ON articles USING btree (slug);

CREATE INDEX idx_articles_tags_gin ON articles USING gin (tags);

CREATE INDEX idx_articles_visibility ON articles USING btree (visibility);

CREATE INDEX idx_audit_events_action ON audit_events USING btree (action);

CREATE INDEX idx_audit_events_actor_id ON audit_events USING btree (actor_id);

CREATE UNIQUE INDEX idx_audit_events_auth_request_id ON audit_events USING btree (auth_request_id);

CREATE INDEX idx_audit_events_client_id ON audit_events USING btree (client_id);

CREATE INDEX idx_audit_events_request_id ON audit_events USING btree (request_id);

CREATE INDEX idx_audit_events_target_id ON audit_events USING btree (target_id);

CREATE INDEX idx_audit_oidc_client_actor ON audit_events USING btree (client_id, actor_id, created_at DESC) WHERE (((action)::text = 'oidc.login'::text) AND ((outcome)::text = 'success'::text));

CREATE INDEX idx_audit_page ON audit_events USING btree (created_at DESC, id DESC);

CREATE INDEX idx_audit_session_actor ON audit_events USING btree (actor_id, created_at DESC) WHERE (((action)::text = 'session.login'::text) AND ((outcome)::text = 'success'::text));

CREATE INDEX idx_ceremony_account ON passkey_ceremonies USING btree (account_id);

CREATE INDEX idx_clients_owner_page ON o_id_c_clients USING btree (owner_id, created_at DESC, id);

CREATE INDEX idx_clients_page ON o_id_c_clients USING btree (created_at DESC, id);

CREATE INDEX idx_comments_account_id ON comments USING btree (account_id);

CREATE INDEX idx_comments_article_id ON comments USING btree (article_id);

CREATE INDEX idx_comments_created_at ON comments USING btree (created_at);

CREATE INDEX idx_comments_is_spam ON comments USING btree (is_spam);

CREATE INDEX idx_comments_reply_to ON comments USING btree (reply_to);

CREATE INDEX idx_comments_thread_page ON comments USING btree (article_id, reply_to, created_at DESC, id DESC) WHERE (is_spam = false);

CREATE INDEX idx_email ON comments USING btree (email);

CREATE INDEX idx_email_actions_account_id ON email_actions USING btree (account_id);

CREATE INDEX idx_email_actions_expires_at ON email_actions USING btree (expires_at);

CREATE UNIQUE INDEX idx_email_actions_token_hash ON email_actions USING btree (token_hash);

CREATE UNIQUE INDEX idx_email_tracking_token ON comments USING btree (email_tracking_token);

CREATE INDEX idx_external_identities_account_id ON external_identities USING btree (account_id);

CREATE INDEX idx_feed_visits_created_at ON feed_visits USING btree (created_at);

CREATE INDEX idx_feed_visits_ip ON feed_visits USING btree (ip);

CREATE INDEX idx_login_sessions_account_id ON login_sessions USING btree (account_id);

CREATE INDEX idx_login_sessions_expires_at ON login_sessions USING btree (expires_at);

CREATE UNIQUE INDEX idx_login_sessions_token_hash ON login_sessions USING btree (token_hash);

CREATE INDEX idx_login_summary_actor ON login_summaries USING btree (action, actor_id);

CREATE INDEX idx_nickname_email ON comments USING btree (nickname, email);

CREATE INDEX idx_o_auth_attempts_expires_at ON o_auth_attempts USING btree (expires_at);

CREATE UNIQUE INDEX idx_o_auth_attempts_state_hash ON o_auth_attempts USING btree (state_hash);

CREATE INDEX idx_o_id_c_access_tokens_account_id ON o_id_c_access_tokens USING btree (account_id);

CREATE INDEX idx_o_id_c_access_tokens_client_id ON o_id_c_access_tokens USING btree (client_id);

CREATE INDEX idx_o_id_c_access_tokens_expires_at ON o_id_c_access_tokens USING btree (expires_at);

CREATE INDEX idx_o_id_c_auth_requests_account_id ON o_id_c_auth_requests USING btree (account_id);

CREATE INDEX idx_o_id_c_auth_requests_client_id ON o_id_c_auth_requests USING btree (client_id);

CREATE UNIQUE INDEX idx_o_id_c_auth_requests_code_hash ON o_id_c_auth_requests USING btree (code_hash);

CREATE INDEX idx_o_id_c_auth_requests_expires_at ON o_id_c_auth_requests USING btree (expires_at);

CREATE INDEX idx_o_id_c_consents_client_id ON o_id_c_consents USING btree (client_id);

CREATE INDEX idx_o_id_c_refresh_tokens_account_id ON o_id_c_refresh_tokens USING btree (account_id);

CREATE INDEX idx_o_id_c_refresh_tokens_client_id ON o_id_c_refresh_tokens USING btree (client_id);

CREATE INDEX idx_o_id_c_refresh_tokens_expires_at ON o_id_c_refresh_tokens USING btree (expires_at);

CREATE UNIQUE INDEX idx_o_id_c_refresh_tokens_token_hash ON o_id_c_refresh_tokens USING btree (token_hash);

CREATE INDEX idx_o_id_c_signing_keys_active ON o_id_c_signing_keys USING btree (active);

CREATE INDEX idx_oauth_attempt_account ON o_auth_attempts USING btree (account_id);

CREATE UNIQUE INDEX idx_passkey_ceremonies_cookie_hash ON passkey_ceremonies USING btree (cookie_hash);

CREATE INDEX idx_passkey_ceremonies_expires_at ON passkey_ceremonies USING btree (expires_at);

CREATE INDEX idx_passkeys_account_id ON passkeys USING btree (account_id);

CREATE UNIQUE INDEX idx_passkeys_credential_id ON passkeys USING btree (credential_id);

CREATE INDEX idx_redirect_rules_article_id ON redirect_rules USING btree (article_id);

CREATE UNIQUE INDEX idx_redirect_rules_source_path ON redirect_rules USING btree (source_path);

ALTER TABLE ONLY o_id_c_access_tokens
    ADD CONSTRAINT access_token_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_access_tokens
    ADD CONSTRAINT access_token_client FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_auth_requests
    ADD CONSTRAINT auth_request_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_auth_requests
    ADD CONSTRAINT auth_request_client FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE;

ALTER TABLE ONLY passkey_ceremonies
    ADD CONSTRAINT ceremony_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_clients
    ADD CONSTRAINT client_owner FOREIGN KEY (owner_id) REFERENCES accounts(id) ON DELETE RESTRICT;

ALTER TABLE ONLY o_id_c_consents
    ADD CONSTRAINT consent_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_consents
    ADD CONSTRAINT consent_client FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE;

ALTER TABLE ONLY email_actions
    ADD CONSTRAINT email_action_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY external_identities
    ADD CONSTRAINT external_identity_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY article_histories
    ADD CONSTRAINT fk_articles_article_histories FOREIGN KEY (article_id) REFERENCES articles(id);

ALTER TABLE ONLY articles
    ADD CONSTRAINT fk_articles_author FOREIGN KEY (author_id) REFERENCES accounts(id);

ALTER TABLE ONLY articles
    ADD CONSTRAINT fk_articles_chapters FOREIGN KEY (book_refer) REFERENCES articles(id);

ALTER TABLE ONLY comments
    ADD CONSTRAINT fk_articles_comments FOREIGN KEY (article_id) REFERENCES articles(id);

ALTER TABLE ONLY articles
    ADD CONSTRAINT fk_articles_updated_by FOREIGN KEY (updated_by_id) REFERENCES accounts(id) ON DELETE RESTRICT;

ALTER TABLE ONLY comments
    ADD CONSTRAINT fk_comments_account FOREIGN KEY (account_id) REFERENCES accounts(id);

ALTER TABLE ONLY comments
    ADD CONSTRAINT fk_comments_child_comments FOREIGN KEY (reply_to) REFERENCES comments(id);

ALTER TABLE ONLY article_histories
    ADD CONSTRAINT history_editor_account FOREIGN KEY (editor_id) REFERENCES accounts(id) ON DELETE RESTRICT;

ALTER TABLE ONLY article_histories
    ADD CONSTRAINT history_updated_by_account FOREIGN KEY (updated_by_id) REFERENCES accounts(id) ON DELETE RESTRICT;

ALTER TABLE ONLY o_auth_attempts
    ADD CONSTRAINT oauth_attempt_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY passkeys
    ADD CONSTRAINT passkey_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_refresh_tokens
    ADD CONSTRAINT refresh_token_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;

ALTER TABLE ONLY o_id_c_refresh_tokens
    ADD CONSTRAINT refresh_token_client FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE;

ALTER TABLE ONLY login_sessions
    ADD CONSTRAINT session_account FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE;
