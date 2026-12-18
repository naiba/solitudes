# 数据库结构约定

- gorm 的 type 标签要写成 PostgreSQL format_type 报告的名字（数组写 character varying(255)[]），指针字段不写 default:NULL，否则每次启动都会 ALTER 列，articles.tags 的 GIN 索引会在排他锁下重建；回归测试是 TestPostgresRepeatedStartupLeavesTheSchemaAlone（确认 2026-12-15）。
- 队列类查询的布尔条件写成字面量（needs_check、NOT failed、status = 'pending'、thread_fetch_pending），这样才能用上对应的部分索引：pgx 默认缓存语句，参数化写法走通用计划时用不上部分索引（确认 2026-12-15）。
- gorm 不会删除模型里去掉的索引和列；去掉的索引名要加进 database_schema.go 的 obsoleteIndexes，去掉的列按 article_histories.desc 的写法先判断列存在再删（确认 2026-12-15）。
- 外站帖子的来源、收件人和回应通过外键随帖子级联删除，会员相关表通过外键关联 accounts；actor_keys.account_id 保持 text，因为实例账号用空字符串（确认 2026-12-15）。
- 已上线库（origin/master）里已有 webmentions、sent_webmentions、actor_keys、fediverse_followers、remote_actors、fediverse_deliveries，改这些表要兼容已有数据；其余联邦和关注相关的表还没上线（确认 2026-12-15）。
- 33e8026 的关注者表没有 follow_id，投递表没有 activity、object_id，真实旧表见 internal/deployedschema；只有中间版本可能留下 NULL，保留 FillColumnsBeforeAutoMigrate 并分别测两种升级路径，避免空串等值条件漏掉旧行（确认 2026-12-17）。
- 连 PostgreSQL 的测试（TestPostgres* 函数）放进带 //go:build postgres_test 的 _postgres_test.go 文件：CI 跑普通 go test ./... 时也设置了 DSN，不带标签就会多连一次库（确认 2026-12-15）。
