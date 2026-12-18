# 出站请求与联邦对象 ID

- 出站失败分本站侧和对方侧（egress.IsLocal，见 router/outgoing_failures.go 的 takeLocalFailure）：本站侧只推迟 5 分钟，不计次、不删除、不判失败，同一工作本站侧失败满 72 小时后按对方故障计；新增出站队列要存 LocalFailureSince 并接入这条规则，即时请求（收件箱取密钥、图片代理）遇到本站侧失败回 503 且不记失败（确认 2026-12-16）。
- 出站工作中的数据库错误用 outgoingDatabaseFailure 分类（SQLSTATE 22 类算对方数据问题，其余算本站侧）；任何队列遇到 22 类都要计次或丢弃，不能让行原地不动；重新排队的路径统一用 outgoing_failures.go 里的 deliveryRestart、outgoingWebmentionRestart、webmentionRecheck，它们会清空 LocalFailureSince（确认 2026-12-16）。
- 远端文本入库统一由 model.KeepTextValid（包在 gorm 连接池外，newDatabase 和测试库都要套）规整为合法 UTF-8 并去掉 NUL，各处不再单独清洗（确认 2026-12-16）。
- 代理回报“目标连不上”时，egress 会用同一代理连一次 DoH 解析服务器（结果缓存 30 秒），连不上就算本站侧：Tor 等代理自身断线时对所有目标都回 0x01 或 TTL expired（确认 2026-12-16）。
- 每站整轮预算 1 分钟，超额主机从后续批次排除，没开始的行不计已处理；queueHost 和 SQL 都保留转义、去掉用户信息并小写主机和端口，文章撤回还要按历史发送过的 source 重发 Webmention（确认 2026-12-17）。
- 投递和外发 Webmention 都是 POST，用 egress.PostRedirects：只跟随 307/308（受客户端原有检查和端口限制），301/302/303 当作对方的回答；所有客户端共用 egress.MaxRedirects（5 跳，超限为 ErrTooManyRedirects）；投递只在同一服务器内跟随且不降到 http（deliveryRedirectAllowed），按新地址重新签名，收到跳转之后出的错只给这一条记失败，不算整台服务器连不上；两个 POST 队列去掉抓取客户端自带的 15 秒，按各自 context 计时（确认 2026-12-16）。
- 外发 Webmention 同一端点主机一次一个（serverLocks，等待受 ctx 控制，超过 endpointTurnWait 按本站侧推迟），发现端点、等锁、发送各自计时（确认 2026-12-16）。
- 决定发给谁、谁能读、存不存的查询（父评论、讨论根、Feed 归属、签名者等）只有 ErrRecordNotFound 算不存在，其他错误要上抛让 inbox 回 503 或中止操作；只影响显示的查询可以降级（确认 2026-12-16）。
- 保存和外发排队必须在同一事务里一起成功或一起失败（用户 2026-12-16 要求）：评论、回复、私信、点赞、关注/取关、资料、文章发布/修改/撤下/删除、管理员隐藏/恢复/删除评论都先在事务外准备好投递和 Webmention（outgoingWork），事务里只经 tx 写入（事务里再经 solitudes.System.DB 读会等第二个连接，连接池占满时永远等下去），失败时整个请求失败并带回草稿（资料页用 showProfileDraft，会员和管理员都一样，用户 2026-12-16 要求），不靠日志兜底（确认 2026-12-16）。
- 使用 work.dependsOn 的路径按 preparedState 在锁内比对，变化时重新准备或回 409，其他投递还需发送时复核；锁顺序为跳转规则→账号→文章→评论→验证链接，OIDC 为账号→应用→授权请求，关闭评论时的隐藏标记取锁内值（确认 2026-12-17）。
- 文章 Update 总带 updated（毫秒），改标签在同一事务里写新的 updated_at：Mastodon 只采用比已存编辑时间新的 Update（确认 2026-12-16）。
- 投递资格和对象可见性仅缓存一批，账号同步每轮至多一次；暂停仅允许撤回和资料 Update，关闭联邦期间撤回也要抵消排队内容，整机放弃时 Delete、Undo、Reject 保留独立重试机会（确认 2026-12-17）。
- 封禁账号发 Reject，封禁服务器不发；清理和投递按实际收件人、关注关系和个人及共享 inbox 判断，POST 前再查新封禁，不能按单一收件箱删掉其他人的投递（确认 2026-12-17）。
- 只有“公开且是文章模板”才上联邦（federatesAsArticle）：页面下的评论不发，文章改成页面按撤下处理（确认 2026-12-16）。
- 取消点赞/转发/关注、重新请求关注只在行还是读到的那一行时生效（删除和更新检查 RowsAffected），否则回滚不发 Undo/Follow（确认 2026-12-16）。
- 会员或外站地址只连 80 和 443，图片封禁按规范化基础地址跨 HTTP/HTTPS 生效，解封需保留其他变体，缓存引用批查函数为 imagesStillUsed（确认 2026-12-17）。
- 文章离开公开后再公开，文章和其评论的对象 ID 带代数后缀 /gN（Article.FederationGeneration）：Mastodon 为删除过的 URI 永久保留 tombstone，GoToSocial 保留“deleted status”占位，沿用旧 ID 的 Create 两边都会静默不显示（2026-12-16 用 GoToSocial 0.22.6 实测）；代数在 publishHandler 的保存事务里随可见性一起写入，Delete 和撤回评论用保存前的代数（确认 2026-12-16）。
