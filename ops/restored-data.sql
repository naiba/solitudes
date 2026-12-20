BEGIN READ ONLY;
SET LOCAL statement_timeout = '90s';
DO $checks$
BEGIN
    IF NOT EXISTS (SELECT FROM accounts WHERE role = 'admin' AND disabled_at IS NULL) THEN
        RAISE EXCEPTION 'No enabled administrator';
    END IF;
    IF EXISTS (SELECT FROM articles WHERE slug IS NULL OR slug = '' OR visibility IS NULL
               OR visibility NOT IN ('public', 'members', 'editors', 'private')) THEN
        RAISE EXCEPTION 'Invalid article address or visibility';
    END IF;
    IF EXISTS (SELECT FROM comments c LEFT JOIN articles a ON c.article_id = a.id
               WHERE c.article_id IS NOT NULL AND a.id IS NULL) THEN
        RAISE EXCEPTION 'Missing comment target';
    END IF;
    IF EXISTS (SELECT FROM articles WHERE topic_poll IS NOT NULL AND topic_poll <> 'null'
               AND (jsonb_array_length(topic_poll->'Choices') IS NULL
                    OR jsonb_array_length(topic_poll->'Choices') < 2
                    OR jsonb_array_length(topic_poll->'Choices') IS DISTINCT FROM
                       jsonb_array_length(topic_poll->'Counts'))) THEN
        RAISE EXCEPTION 'Invalid poll choices or tally';
    END IF;
    -- Imported historical totals can exceed the number of recorded ballots.
    IF EXISTS (SELECT FROM topic_votes v LEFT JOIN articles a ON v.article_id = a.id
               WHERE v.choice < 0 OR v.choice >= coalesce(jsonb_array_length(a.topic_poll->'Choices'), 0)) THEN
        RAISE EXCEPTION 'Ballot refers to a missing choice';
    END IF;
    IF EXISTS (SELECT FROM followed_sources f LEFT JOIN feed_sources s ON f.target = s.url
               WHERE f.kind = 'feed' AND f.state IN ('active','failing') AND s.url IS NULL) THEN
        RAISE EXCEPTION 'Active subscription without feed state';
    END IF;
END
$checks$;
SELECT (SELECT count(*) FROM accounts) AS accounts,
       (SELECT count(*) FROM articles) AS articles,
       (SELECT count(*) FROM comments) AS comments,
       (SELECT count(*) FROM feed_sources) AS feeds,
       (SELECT count(*) FROM fediverse_deliveries) AS deliveries;
COMMIT;
