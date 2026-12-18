# 本机测试与开发站

- 容器重建后，先确认测试服务、专用测试库和配置均可用。
- 平台限制：Codex 会话里跑不了 claude CLI（缺平台托管设置），办公室 Claude 成员的 Bash 子进程也没有模型凭据，平台 Claude 会话禁用了内置技能（/review 不可用）；要 Claude 审查需用户在工作台建会话（确认 2026-12-14）。
- 开发站初始化后再导入测试数据。不要按命令行片段批量终止进程。
- 截图使用独立测试数据。长截图应缩小或分段检查。
- 浏览器测试需匹配预装浏览器的修订号。
- 长测试用 setsid nohup 启动；完整矩阵运行时不要另起 Playwright，也不要改模板、CSS 或 spec（每个主题启动时才读取）（确认 2026-12-13）。
- -run TestBrowserThemeMatrix 会连带运行 TestBrowserThemeMatrixPagination；只跑一个主题用 -run 'TestBrowserThemeMatrix(Pagination)?/indie'（确认 2026-12-13）。
- 浏览器矩阵三个主题串行共用一个测试库：被用例改动的种子数据在每个主题开始前重置（如 resetFediverseAdminFixture），前面的用例会改读者密码，后面登录用编辑账号（确认 2026-12-14）。
- 参考站 isellsoap.net 的尺寸以它内联的 CSS 为准（curl 后取 style 标签），不凭截图估（确认 2026-12-13）。
- 本机完整矩阵约 25 分钟，要设 SOLITUDES_E2E_TIMEOUT（确认 2026-12-13）。
- go test ./... 不带 tag 和带 -tags postgres_test 都要跑（确认 2026-12-12）。
- 开工前先 git fetch：本地 master 曾落后 origin，git status 不提示（确认 2026-12-04）。
- 测试外部图片时使用隔离的测试代理，结束后恢复配置。
- 后台保存设置会把 data/conf.yml 重写成 4 空格缩进（switch-theme.sh 已兼容）（确认 2026-12-14）。
- 构造关注和私下回复的示例数据时，使用测试站的基准地址。
- Playwright 里会弹 alert 的点击先拿 promise，处理完对话框再 await，否则互相等到超时（确认 2026-12-14）。
- 测试里 followableServer.note() 的受众是 []string，直接传给 readRemotePost 会被当成私信，先 JSON 编解码（确认 2026-12-15）。
- 性能测试使用隔离数据库和模拟远端服务，分别测量读写和后台任务。
