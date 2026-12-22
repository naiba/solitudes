package model

import (
	"fmt"

	"github.com/lib/pq"
	"gorm.io/gorm"
)

// Recipient IDs can exceed a GIN key. Index ordinary lists and keep
// oversized lists in a separate partial index for exact fallback checks.
const (
	PrivateRecipientsSQL = "direct_to || ' ' || private_to"
	PostRecipientsSQL    = "addressees"
)

// RecipientMatchSQL matches whole actor IDs and mirrors the partial indexes.
// Use ANY for oversized lists so PostgreSQL cannot factor a shared array
// predicate out of both branches and bypass the partial indexes.
func RecipientMatchSQL(list, actor string) string {
	match := "string_to_array(" + list + ",' ') @> ARRAY[(" + actor + ")]::text[]"
	return "((octet_length(" + list + ")<=2400 AND " + match + ") OR (octet_length(" + list + ")>2400 AND (" + actor + ")=ANY(string_to_array(" + list + ",' '))))"
}

// MigrateDatabasePolicy is an explicit, repeatable PostgreSQL migration run
// after AutoMigrate. Never deduplicate or discard
// conflicting user data to make a constraint succeed: abort startup instead.
func MigrateDatabasePolicy(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		// DDL must never fall through search_path into another schema when a
		// table or index is absent locally (including repeat migrations/tests).
		schema, err := currentDatabaseSchema(tx)
		if err != nil {
			return err
		}
		// The operator class may live in public even when this installation
		// owns a separate schema. Resolve it before narrowing the DDL path.
		var trigrams string
		if err := tx.Raw(`SELECT n.nspname FROM pg_catalog.pg_extension e
			JOIN pg_catalog.pg_namespace n ON n.oid = e.extnamespace
			WHERE e.extname = 'pg_trgm' AND has_schema_privilege(n.oid, 'USAGE')
			  AND (n.nspname = 'public' OR n.nspname = ANY(current_schemas(false)))`).Scan(&trigrams).Error; err != nil {
			return err
		}
		if err := tx.Exec("SET LOCAL search_path TO " + schema).Error; err != nil {
			return err
		}
		if err := tx.Exec(`SET LOCAL lock_timeout = '5s'`).Error; err != nil {
			return err
		}
		// The old array was newest first. Only live posts can be saved.
		// Preserve order even when two strings represented the same UUID,
		// and remove the array in this transaction so unsaves stay final.
		if err := tx.Exec(`DO $saved$ BEGIN
			IF EXISTS (SELECT FROM information_schema.columns WHERE table_schema=current_schema()
				AND table_name='accounts' AND column_name='saved_posts') THEN
				LOCK TABLE accounts IN ACCESS EXCLUSIVE MODE;
				INSERT INTO saved_remote_posts(account_id,post_id,saved_at)
					SELECT a.id,p.id,now() - min(s.position) * interval '1 microsecond'
					FROM accounts a CROSS JOIN LATERAL unnest(a.saved_posts) WITH ORDINALITY AS s(id,position)
					JOIN remote_posts p ON p.id=s.id::uuid AND p.deleted_at IS NULL
					GROUP BY a.id,p.id;
				ALTER TABLE accounts DROP COLUMN saved_posts;
			END IF;
		END $saved$`).Error; err != nil {
			return fmt.Errorf("migrate saved remote posts: %w", err)
		}
		for _, item := range []struct{ table, name, definition string }{
			{"accounts", "accounts_role_valid", "CHECK (role IN ('admin', 'editor', 'user'))"},
			{"articles", "articles_visibility_valid", "CHECK (visibility IN ('public', 'members', 'editors', 'private'))"},
			// Sections can themselves be books. Only Article can use this
			// hierarchy or a page template. NULL must not bypass the check.
			{"articles", "articles_publication_type_valid", `CHECK (object_type = 'Article' OR
				(object_type IN ('Note','Question') AND template_id IS NOT DISTINCT FROM 1
				AND is_book IS NOT TRUE AND book_refer IS NULL))`},
			// Poll rendering indexes Counts by the position in Choices.
			// Absent polls have historically used both SQL and JSON null.
			{"articles", "articles_poll_valid", `CHECK (CASE
				WHEN object_type <> 'Question' THEN note_poll IS NULL OR note_poll = 'null'::jsonb
				WHEN jsonb_typeof(note_poll->'Choices')='array' AND jsonb_typeof(note_poll->'Counts')='array'
				THEN jsonb_array_length(note_poll->'Choices') >= 2
					AND jsonb_array_length(note_poll->'Choices') = jsonb_array_length(note_poll->'Counts')
				ELSE false END)`},
			// A standalone direct message has neither target.
			{"comments", "comments_single_target", "CHECK (article_id IS NULL OR remote_post_id IS NULL)"},
			{"article_histories", "history_editor_account", "FOREIGN KEY (editor_id) REFERENCES accounts(id) ON DELETE RESTRICT"},
			{"article_histories", "history_updated_by_account", "FOREIGN KEY (updated_by_id) REFERENCES accounts(id) ON DELETE RESTRICT"},
			{"login_sessions", "session_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"email_actions", "email_action_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"external_identities", "external_identity_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"passkeys", "passkey_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"passkey_ceremonies", "ceremony_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"o_auth_attempts", "oauth_attempt_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"form_submissions", "form_submission_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"o_id_c_clients", "client_owner", "FOREIGN KEY (owner_id) REFERENCES accounts(id) ON DELETE RESTRICT"},
			{"o_id_c_consents", "consent_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"o_id_c_consents", "consent_client", "FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE"},
			{"o_id_c_auth_requests", "auth_request_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"o_id_c_auth_requests", "auth_request_client", "FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE"},
			{"o_id_c_access_tokens", "access_token_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"o_id_c_access_tokens", "access_token_client", "FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE"},
			{"o_id_c_refresh_tokens", "refresh_token_account", "FOREIGN KEY (account_id) REFERENCES accounts(id) ON DELETE CASCADE"},
			{"o_id_c_refresh_tokens", "refresh_token_client", "FOREIGN KEY (client_id) REFERENCES o_id_c_clients(id) ON DELETE CASCADE"},
		} {
			var exists bool
			if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = to_regclass(?) AND conname = ?)`, item.table, item.name).Scan(&exists).Error; err != nil {
				return err
			}
			if !exists {
				// All identifiers and expressions are static developer-owned SQL.
				if err := tx.Exec("ALTER TABLE " + item.table + " ADD CONSTRAINT " + item.name + " " + item.definition).Error; err != nil {
					return fmt.Errorf("add %s (repair conflicting data before retrying): %w", item.name, err)
				}
			}
		}
		for _, ddl := range []string{
			`CREATE INDEX IF NOT EXISTS idx_articles_author_page ON articles (author_id, created_at DESC, id DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_articles_page ON articles (created_at DESC, id DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_comments_mention_targets ON comments USING gin (jsonb_path_query_array(mention_targets, '$.*')) WHERE mention_targets IS NOT NULL`,
			`CREATE INDEX IF NOT EXISTS idx_comments_thread_page ON comments (article_id, reply_to, created_at DESC, id DESC) WHERE is_spam = false`,
			// Members' replies to other sites and private messages are few
			// among the comments: counted for the comment review and each
			// member's sending quota, they were found by reading every
			// comment.
			`CREATE INDEX IF NOT EXISTS idx_comments_conversations ON comments (account_id, created_at) WHERE remote_post_id IS NOT NULL OR direct_to <> ''`,
			// The reading page checks every post its follows brought for
			// being kept (not deleted) and for its audience, and the
			// following list counts each source's kept posts: from this
			// index, without reading the posts. (A hold is the recipient's,
			// see RemotePostRecipient.HeldAsSpam.)
			`CREATE INDEX IF NOT EXISTS idx_remote_posts_listed ON remote_posts (id) INCLUDE (visibility) WHERE deleted_at IS NULL`,
			// A post arriving from the fediverse looks for its feed entry by
			// address, and a feed entry for its fediverse copy: without an
			// index every arriving post read the whole table. Hash, as an
			// address is the sender's and has no length a btree entry fits.
			`CREATE INDEX IF NOT EXISTS idx_remote_posts_url ON remote_posts USING hash (url)`,
			// Removing content checks whether its pictures are still shown
			// elsewhere before dropping their cached copies; these columns
			// were read in full for every picture. Hash, as the addresses
			// are other sites'; partial, as most rows have none.
			`CREATE INDEX IF NOT EXISTS idx_comments_remote_permalink ON comments USING hash (remote_url) WHERE source='activitypub'`,
			`CREATE INDEX IF NOT EXISTS idx_comments_remote_avatar ON comments USING hash (remote_avatar) WHERE remote_avatar <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_remote_posts_author_icon ON remote_posts USING hash (author_icon) WHERE author_icon <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_webmentions_author_photo ON webmentions USING hash (author_photo) WHERE author_photo <> ''`,
			// A deleted remote account is looked up by its address in the
			// replies it left: the whole table was read on every deletion
			// broadcast. (Its follows: see FediverseFollower.ActorID.)
			`CREATE INDEX IF NOT EXISTS idx_comments_remote_author_url ON comments USING hash (remote_author_url) WHERE remote_author_url <> ''`,
			`CREATE INDEX IF NOT EXISTS idx_comment_recipients ON comments USING gin (string_to_array(direct_to||' '||private_to,' ')) WHERE private AND octet_length(direct_to||' '||private_to)<=2400`,
			`CREATE INDEX IF NOT EXISTS idx_long_comment_recipients ON comments (id) WHERE private AND octet_length(direct_to||' '||private_to)>2400`,
			`CREATE INDEX IF NOT EXISTS idx_post_recipients ON remote_posts USING gin (string_to_array(addressees,' ')) WHERE addressees<>'' AND octet_length(addressees)<=2400`,
			`CREATE INDEX IF NOT EXISTS idx_long_post_recipients ON remote_posts (id) WHERE addressees<>'' AND octet_length(addressees)>2400`,
			`CREATE INDEX IF NOT EXISTS idx_accounts_page ON accounts (created_at DESC, id DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_clients_owner_page ON o_id_c_clients (owner_id, created_at DESC, id)`,
			`CREATE INDEX IF NOT EXISTS idx_clients_page ON o_id_c_clients (created_at DESC, id)`,
			`CREATE INDEX IF NOT EXISTS idx_audit_page ON audit_events (created_at DESC, id DESC)`,
			`CREATE INDEX IF NOT EXISTS idx_audit_session_actor ON audit_events (actor_id, created_at DESC) WHERE action = 'session.login' AND outcome = 'success'`,
			`CREATE INDEX IF NOT EXISTS idx_audit_oidc_client_actor ON audit_events (client_id, actor_id, created_at DESC) WHERE action = 'oidc.login' AND outcome = 'success'`,
			`CREATE INDEX IF NOT EXISTS idx_login_summary_actor ON login_summaries (action, actor_id)`,
			`CREATE INDEX IF NOT EXISTS idx_ceremony_account ON passkey_ceremonies (account_id)`,
			`CREATE INDEX IF NOT EXISTS idx_oauth_attempt_account ON o_auth_attempts (account_id)`,
		} {
			if err := tx.Exec(ddl).Error; err != nil {
				return fmt.Errorf("database index migration: %w", err)
			}
		}
		// Restrict the GIN index to possible public matches. The query
		// still checks the current article, account and entire reply chain.
		if trigrams != "" {
			if err := tx.Exec(`CREATE INDEX IF NOT EXISTS idx_comments_search ON comments
				USING gin (content ` + pq.QuoteIdentifier(trigrams) + `.gin_trgm_ops)
				WHERE NOT is_spam AND NOT held_while_closed AND NOT private
				AND remote_post_id IS NULL AND direct_to = ''`).Error; err != nil {
				return fmt.Errorf("index comment search: %w", err)
			}
		}
		return nil
	})
}

func currentDatabaseSchema(db *gorm.DB) (string, error) {
	var schema string
	if err := db.Raw(`SELECT current_schema()`).Scan(&schema).Error; err != nil {
		return "", err
	}
	if schema == "" {
		return "", fmt.Errorf("database operation requires a current schema")
	}
	return pq.QuoteIdentifier(schema), nil
}
