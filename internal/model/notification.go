package model

import (
	"strings"
	"time"

	"github.com/lib/pq"
	"gorm.io/gorm"
)

// Never store payloads, raw errors or binding secrets.
// A completed row is also the deduplication receipt for replayed activity.
type NotificationDelivery struct {
	ID            int64     `gorm:"primaryKey"`
	Origin        string    `gorm:"not null;uniqueIndex:notification_event"`
	EventID       string    `gorm:"not null;uniqueIndex:notification_event"`
	Recipient     string    `gorm:"not null;uniqueIndex:notification_event;index:notification_recipient_history,priority:1"`
	Channel       string    `gorm:"not null;uniqueIndex:notification_event"`
	Kind          string    `gorm:"not null"`
	CreatedAt     time.Time `gorm:"not null;index:notification_recipient_history,priority:2,sort:desc;index:notification_history,sort:desc"`
	NextAttemptAt time.Time `gorm:"not null;index:notification_due,where:finished_at IS NULL"`
	Attempts      int       `gorm:"not null;default:0"`
	// Manual retries have a new automatic retry budget. Keep the event's
	// original time for binding checks and all prior attempts for review.
	RetriedAt     *time.Time
	PriorAttempts int        `gorm:"not null;default:0"`
	FinishedAt    *time.Time `gorm:"index:notification_finished,where:finished_at IS NOT NULL"`
	// Record the target with each outcome. Retries resolve the recipient
	// again and may succeed at a different address.
	SentTo       string `gorm:"not null;default:''" json:"-"`
	LastFailedTo string `gorm:"not null;default:''" json:"-"`
	// Retain the last failure across recovery. Only allowlisted labels or
	// protocol status codes go into this field.
	LastErrorCode string `gorm:"not null;default:''"`
	LastFailedAt  *time.Time
	Outcome       string `gorm:"not null;default:''"`
}

var DefaultNotificationChannels = pq.StringArray{
	"email:comment", "email:reply", "email:mention", "email:message", "email:follow_request", "email:quote_request", "email:webmention",
	"telegram:comment", "telegram:reply", "telegram:mention", "telegram:message", "telegram:follow_request", "telegram:quote_request", "telegram:follow", "telegram:webmention",
}

func (a *Account) NotificationChoices() pq.StringArray {
	if a.NotificationChannels == nil {
		return DefaultNotificationChannels
	}
	return a.NotificationChannels
}

// A follow can be undone and repeated, and its remote ID is unbounded.
// The actor and timestamp distinguish reused and empty Follow IDs.
const FollowNoticeKey = "encode(sha256(convert_to(jsonb_build_array(actor_id,follow_id,extract(epoch from created_at))::text,'UTF8')),'hex')"

// Row triggers cover bulk moderation, inbox upserts and local writes in the
// same transaction. Installing them never enumerates historical activity.
func MigrateNotifications(db *gorm.DB) error {
	return db.Transaction(func(tx *gorm.DB) error {
		schema, err := currentDatabaseSchema(tx)
		if err != nil {
			return err
		}
		if err = tx.Exec("SET LOCAL search_path TO " + schema).Error; err != nil {
			return err
		}
		if err = tx.Exec("SET LOCAL lock_timeout='5s'").Error; err != nil {
			return err
		}
		if err := tx.AutoMigrate(&NotificationDelivery{}); err != nil {
			return err
		}
		defaults, err := DefaultNotificationChannels.Value()
		if err != nil {
			return err
		}
		if err = tx.Exec(strings.ReplaceAll(notificationFunctions, "@defaults@", pq.QuoteLiteral(defaults.(string)))).Error; err != nil {
			return err
		}
		for _, source := range []struct{ table, changes string }{
			{"comments", "INSERT OR UPDATE OF is_spam, held_while_closed"},
			{"article_likes", "INSERT"}, {"article_actions", "INSERT"},
			{"comment_reactions", "INSERT OR UPDATE OF held_while_closed"},
			{"webmentions", "INSERT OR UPDATE OF status,is_spam,held_while_closed"},
			{"remote_post_recipients", "INSERT OR UPDATE OF mentioned,public_mention,held_as_spam"},
			{"fediverse_followers", "INSERT OR UPDATE OF pending,follow_id"},
			{"quote_grants", "INSERT"}, {"content_reports", "INSERT"},
			{"fediverse_deliveries", "INSERT OR UPDATE OF failed"},
			{"outgoing_webmentions", "INSERT OR UPDATE OF status"},
		} {
			if err = tx.Exec("CREATE OR REPLACE TRIGGER queue_notification AFTER " + source.changes + " ON " + source.table + " FOR EACH ROW EXECUTE FUNCTION record_notification()").Error; err != nil {
				return err
			}
		}
		return nil
	})
}

const notificationFunctions = `
CREATE OR REPLACE FUNCTION queue_personal_notice(who uuid,source_name text,event_key text,event_kind text)
RETURNS void LANGUAGE sql SET search_path FROM CURRENT AS $$
 INSERT INTO notification_deliveries (origin,event_id,recipient,channel,kind,created_at,next_attempt_at)
 SELECT source_name,event_key,who::text,c,event_kind,statement_timestamp(),statement_timestamp()
 FROM accounts CROSS JOIN (VALUES ('email'),('telegram')) channels(c)
 WHERE id=who AND disabled_at IS NULL AND email_verified_at IS NOT NULL
 AND (c='email' OR telegram_chat_id IS NOT NULL)
 AND (c||':'||event_kind)=ANY(coalesce(notification_channels,@defaults@::text[]))
 ON CONFLICT DO NOTHING;
$$;

CREATE OR REPLACE FUNCTION queue_system_notice(event_key text,event_kind text)
RETURNS void LANGUAGE sql SET search_path FROM CURRENT AS $$
 INSERT INTO notification_deliveries (origin,event_id,recipient,channel,kind,created_at,next_attempt_at)
 SELECT event_kind,event_key,id::text,'email',event_kind,statement_timestamp(),statement_timestamp()
 FROM accounts WHERE role='admin' AND disabled_at IS NULL AND email_verified_at IS NOT NULL
 UNION ALL SELECT event_kind,event_key,'system','telegram',event_kind,statement_timestamp(),statement_timestamp()
 ON CONFLICT DO NOTHING;
$$;

CREATE OR REPLACE FUNCTION record_notification() RETURNS trigger LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE owner_id uuid; parent_id uuid; event_kind text; event_key text;
BEGIN
 CASE TG_TABLE_NAME
 WHEN 'comments' THEN
  IF NEW.private OR NEW.held_while_closed THEN RETURN NULL; END IF;
  IF TG_OP='UPDATE' AND NOT OLD.is_spam AND NOT OLD.held_while_closed THEN RETURN NULL; END IF;
  IF NEW.is_spam THEN
   PERFORM queue_system_notice(NEW.id::text,'moderation');
   RETURN NULL;
  END IF;
  IF NEW.reply_to IS NOT NULL THEN
   SELECT account_id INTO parent_id FROM comments WHERE id=NEW.reply_to
    AND article_id IS NOT DISTINCT FROM NEW.article_id AND remote_post_id IS NOT DISTINCT FROM NEW.remote_post_id;
  END IF;
  IF NEW.article_id IS NOT NULL THEN
   SELECT author_id INTO owner_id FROM articles WHERE id=NEW.article_id AND visibility='public';
   IF NOT FOUND THEN RETURN NULL; END IF;
   IF owner_id IS DISTINCT FROM NEW.account_id AND owner_id IS DISTINCT FROM parent_id THEN
    PERFORM queue_personal_notice(owner_id,'article',NEW.id::text,'comment');
   END IF;
  END IF;
  IF parent_id IS NOT NULL AND parent_id IS DISTINCT FROM NEW.account_id THEN
   PERFORM queue_personal_notice(parent_id,CASE WHEN NEW.article_id IS NULL THEN 'discussion' ELSE 'article' END,NEW.id::text,'reply');
  END IF;
  -- The same recipient may be the author, the parent and be named twice.
  -- A direct reply takes priority over a comment, then a mention.
  IF NEW.article_id IS NOT NULL AND NEW.mention_targets IS NOT NULL AND (NEW.account_id IS NOT NULL OR NEW.source='activitypub') THEN
   PERFORM queue_personal_notice(target.id,'article',NEW.id::text,'mention')
    FROM (SELECT DISTINCT value::uuid AS id FROM jsonb_each_text(NEW.mention_targets)
          WHERE value ~ '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$') target
    WHERE target.id IS DISTINCT FROM NEW.account_id AND target.id IS DISTINCT FROM parent_id AND target.id IS DISTINCT FROM owner_id;
  END IF;
 WHEN 'article_likes','article_actions','webmentions' THEN
  SELECT author_id INTO owner_id FROM articles WHERE id=NEW.article_id AND visibility='public';
  IF owner_id IS NULL THEN RETURN NULL; END IF;
  IF TG_TABLE_NAME='webmentions' THEN
   IF NEW.status='verified' AND NOT NEW.is_spam AND NOT NEW.held_while_closed AND NEW.type<>'bookmark'
    AND (TG_OP='INSERT' OR OLD.status<>'verified' OR OLD.is_spam OR OLD.held_while_closed) THEN
    event_kind:=CASE WHEN NEW.type IN ('like','repost') THEN NEW.type ELSE 'webmention' END;
    PERFORM queue_personal_notice(owner_id,'reaction',NEW.id::text,event_kind);
    IF NEW.target_comment_id IS NOT NULL THEN
     SELECT account_id INTO parent_id FROM comments WHERE id=NEW.target_comment_id AND article_id=NEW.article_id;
     IF parent_id IS NOT NULL AND parent_id<>owner_id THEN
      PERFORM queue_personal_notice(parent_id,'reaction',NEW.id::text,event_kind);
     END IF;
    END IF;
   END IF;
  ELSIF owner_id<>NEW.account_id THEN
   IF TG_TABLE_NAME='article_likes' THEN
    PERFORM queue_personal_notice(owner_id,'local',NEW.id::text,'like');
   ELSIF NEW.kind='announce' THEN
    PERFORM queue_personal_notice(owner_id,'boost',NEW.id::text,'repost');
   END IF;
  END IF;
 WHEN 'comment_reactions' THEN
  IF NEW.kind IN ('like','announce') AND NOT NEW.held_while_closed THEN
   SELECT account_id INTO owner_id FROM comments WHERE id=NEW.comment_id;
   IF owner_id IS DISTINCT FROM NEW.account_id THEN
    PERFORM queue_personal_notice(owner_id,'comment_like',NEW.id::text,CASE WHEN NEW.kind='like' THEN 'like' ELSE 'repost' END);
   END IF;
  END IF;
 WHEN 'remote_post_recipients' THEN
  IF NOT NEW.held_as_spam AND (NEW.mentioned OR NEW.public_mention)
   AND (TG_OP='INSERT' OR OLD.held_as_spam OR NOT (OLD.mentioned OR OLD.public_mention)) THEN
   SELECT CASE WHEN visibility='direct' THEN 'message' ELSE 'mention' END INTO event_kind FROM remote_posts WHERE id=NEW.post_id;
   PERFORM queue_personal_notice(NEW.account_id,'mention',NEW.post_id::text,event_kind);
  END IF;
 WHEN 'fediverse_followers' THEN
  IF TG_OP='INSERT' OR OLD.pending<>NEW.pending OR OLD.follow_id<>NEW.follow_id THEN
   SELECT ` + FollowNoticeKey + ` INTO event_key FROM fediverse_followers WHERE account_id=NEW.account_id AND actor_id=NEW.actor_id;
   event_kind:=CASE WHEN NEW.pending THEN 'follow_request' ELSE 'follow' END;
   PERFORM queue_personal_notice(NEW.account_id,event_kind,event_key,event_kind);
  END IF;
 WHEN 'quote_grants' THEN
  IF NEW.state='pending' THEN PERFORM queue_personal_notice(NEW.account_id,'quote_request',NEW.id::text,'quote_request'); END IF;
 WHEN 'content_reports' THEN
  PERFORM queue_system_notice(NEW.id::text,'report');
 WHEN 'fediverse_deliveries' THEN
  IF NEW.failed AND (TG_OP='INSERT' OR NOT OLD.failed) THEN
   PERFORM queue_system_notice(current_date::text,'activity_failure');
  END IF;
 WHEN 'outgoing_webmentions' THEN
  IF NEW.status='failed' AND (TG_OP='INSERT' OR OLD.status<>'failed') THEN
   PERFORM queue_system_notice(current_date::text,'webmention_failure');
  END IF;
 END CASE;
 RETURN NULL;
END $$;`
