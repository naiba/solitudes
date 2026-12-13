# 主题设计定位

- 用户明确要求两个主题拥有独立的 UI/UX 设计，不能只是同一布局换配色；定位适用于所有页面。
- Cactus：源头是 [hexo-theme-cactus](https://github.com/probberechts/hexo-theme-cactus)（“clean and simple theme for a personal website”）。要的是它的干净、简单和生气：强调色标题、“日期 + 标题”的朴素列表、克制的装饰。用户明确纠正过：Cactus **不是**工具/日志/终端风，不要“偏程序员”——不要 `~/` 路径标题、等宽字体的界面文字、`↳`/`→` 之类的符号前缀、`who`/`git log` 式的比喻；等宽只用于代码，日期用正文字体加等宽数字对齐。不用装饰性卡片或期刊式双列标签目录。保持正常可读字号和触控面积。
- Folio：专业期刊风。以编辑式版面、严谨的字号层级、栏目划分和阅读节奏组织内容。
- 两主题都应提高信息密度，通过减少冗余留白和合理分栏实现；登录、注册也要有独立布局，不能只换字体配色。
- 后续主题改动需同时检查布局、信息层级和交互是否符合各自定位，并保持各主题配色的一致性。
- 用户明确要求：内容足够时，首页、读者圈、个人主页、个人中心这类大页面并排的两栏高度要大致相同，不能一栏内容多、另一栏空出一截，主体栏尤其不能空。
- 同一注册账号在个人中心、公开主页、评论等位置使用一致的头像来源：以稳定账号 ID 生成 DiceBear Lorelei 头像，不使用昵称首字或账号邮箱；主题只调整展示样式。游客评论保留已有 Gravatar 规则。

# 主题实现约定（2.2.0 起，已由浏览器契约测试覆盖）

- Cactus 的文章列表是一行一条：日期（首页 `2006-01-02`，按年分组的归档 `01-02`，本地化日期放 `title`）在前，标题后内联作者与计数；日期用正文字体 + `tabular-nums`，不用等宽字体。DOM 顺序保持“标题→作者→日期”，日期列只靠 CSS 网格前置。
- Cactus 各页标题（`.page-title`）与首页分区标题同一写法：强调色、正文字体、无前缀。话题、通知、授权应用用左侧强调线，不用圆角卡片；控件统一 2px 圆角。
- Cactus 只有一套浅色和一套深色（`color-scheme.css`），没有配色设置；页脚是三选一的切换（跟随设备/浅色/深色，读写 `solitudes_theme`），三个选项都显示，当前项加重。放页脚是因为文章页没有站点页头。
- Folio：评论是横线分隔的“来信”（头像悬挂、正文与署名对齐），话题是衬线引文，搜索是单列索引（标题｜摘要），书籍每行一卷，账户工作台是通栏链接；都不用卡片底色。
- Folio 必须保留 Tailwind 2 CDN：站长首页自定义内容使用其工具类（见 `e2e/fixtures/lifelonglearn-hometop.html`）。主题自带等价 reset（`style.css` 顶部），任何主题规则不得依赖该请求；Cactus 的 `m*/p*` 等工具类同理不能删。
- 前台主题截图用 `SOLITUDES_CAPTURE_SITE_THEME=1 go test -tags 'e2e postgres_test' ./router -run TestCaptureSiteThemeScreenshots -count=1` 从真实模板生成（1440×900，与后台截图一致），不要手工截图。

# 大页面的版面构成（已由 `pagination contract: community pages are composed of level sections` 与 `TestSiteThemeCommunityComposition` 覆盖）

- 教训：用户否定过“只把两栏底边凑齐”的做法（裁剪可选行、把文本框拉高、列表中途换成简排）。底边对齐是版面构成的结果，不是目标；先想清楚页面给谁看、内容的主次，再让结构自然不出现“一栏拖着空白”。评审要看整页原尺寸截图，不能只看缩略图和差值。
- 原则：不把“各自增长、互不相干”的两个列表并排（话题↔评论、动态↔成员、文章↔评论）。改成通栏分段，每段自带栅格；只有内容量可控的才并排（头条↔两篇推荐）。
- Folio：首页“期刊周边”是自上而下的“栏目”（`.journal-department`，左侧页边写栏目名，同归档页的年份）：话题两列瀑布（回复预览限 3 条）、来信三列（6 条，先正文后署名）、读者圈一行。读者圈页：动态两列（12 条，同首页“最新文章”栅格）、成员三列卡片。个人主页：文章两列、评论两列（评论正文为主，所评文章为注）。个人中心：左资料、右登录安全（通行密钥和已连接账号是其下的小节），应用链接是下方通栏；简介框只允许小幅伸缩（上限 13rem）。
- Cactus：首页保留两栏，侧栏的“最新评论”是唯一的弹性列表（`.fill-rows`，加载 12 条，只显示放得下的整行，行间均分余量，使侧栏与主栏底边齐平；被裁掉的行由 `main.js` 标 `inert`）。无话题时文章列表显示 10 条。读者圈：通栏动态 + 一人一行的成员列表（昵称、角色、简介首行、加入日期，列对齐）。个人主页：昵称作页标题 + 单列列表（文章同归档页；评论是“日期｜正文｜所评文章”）。个人中心：“设置行”。
- 用户把取舍交给我定，并强调不要同质化：同一页面两个主题要用各自的骨架，而不只是换字体配色。成员：Folio 是三列卡片，Cactus 是一行一人的表；个人主页：Folio 是两列栅格，Cactus 是单列日志；首页：Folio 是通栏栏目，Cactus 是主栏 + 弹性侧栏；个人中心：Folio 两栏，Cactus 设置行。改其中一个主题时不要顺手把另一个改成同样结构。
- 读者圈首页的“新面孔”不重复列出已在“活跃成员”里的人（`readersNotListed`，在路由层处理）；全员都活跃且没有下一页时不渲染“新面孔”标题。
- flex/grid 子项不与内部子元素折叠外边距：把块级栏改成 flex 栏后要显式归零首个标题的上边距和末尾列表的下边距。
- Folio 列表项有入场动画（`fadeInUp`）：测量布局的测试要先等 `document.getAnimations()` 结束，否则会量到位移中的盒子。
- 核对工具：`/root/workspace/solitudes-visual/balance.mjs <theme> <width> <route>…` 报告并排栏“墨迹底边”的差值（被拉伸的盒子高度永远相等，不能用来判断）。

# 本机运行浏览器测试

- 容器内没有 PostgreSQL 和 Docker：需 `apt-get install postgresql` 后 `pg_ctlcluster 18 main start` 并自建专用测试库（装在 /root 之外，容器重建后要重装）。
- 开工前先 `git fetch`：PR 常在 GitHub 上合并，本地 master 曾落后 origin 4 个提交而 `git status` 不提示。
- `e2e` 依赖的 Playwright 版本要与 `/opt/cloudcode-browsers` 里预装的 Chromium 修订号一致（1.65.1 ↔ chromium-1255）；本机无法自行下载浏览器，版本不一致时用 `E2E_CHROMIUM_EXECUTABLE` 指向预装的 chrome。
- 容器重建后预装的 Chromium 修订号可能变化（曾从 1255 变为 1248），`env.sh` 已改为自动取 `/opt/cloudcode-browsers/chromium-*` 并导出 `E2E_CHROMIUM_EXECUTABLE`；PostgreSQL 也要重装并重建 `solitudes_test` 角色和库。
- 本机较慢：全量矩阵约 16 分钟、Folio 单主题约 9 分钟，会撞上默认的每主题 9 分钟预算，本机运行需设置 `SOLITUDES_E2E_TIMEOUT`。GitHub CI 上整套矩阵约 10 分钟，没有这个问题。
- 主题静态资源被浏览器缓存 30 天，改 CSS/JS 后要同步更新模板里的 `?v=`。
- 常驻 fixture 服务（`solitudes-visual/serve.sh`）只实时读取 `/static`，模板在启动时解析一次：改模板后要 `refresh.sh` 重启（`PAGING=1 RICH=0 ./refresh.sh` 换成多页分页 fixture；默认会灌入 `rich-seed.sql` 的成员和评论）。只有分页 fixture 和灌过数据的 fixture 才算“内容足够”。
- 每个内置前台主题都要自带 `static/images/logo.png` 和 `favicon.ico`：没有上传文件时 `/logo.png`、`/favicon.ico` 回退到当前主题，缺失即 404（Folio 曾如此）。
- 清理主题 CSS 的做法：同一服务实例上做改动前后的整页像素对比；逐条声明探测“是否生效”时必须先注入 `transition: none`，否则主题的 reduced-motion 规则（0.01ms 过渡）会让 computed style 滞后而误判。用户正文（`.app-prose`、标题、`code` 等元素选择器）和带状态的规则（`:empty`、`details[open]`、hover）不能靠样本判断，保留。
- 首页“推荐”从阅读量前 10 随机取、单页面不显示标题、Folio 首段首字下沉（含短段落）都是既有测试固定的产品决定，不是缺陷。

- 大段替换 CSS 时不要用“从某注释删到下一个注释”的区间切除：曾因此误删 Cactus 页脚布局、分页和搜索样式。替换前先打印要删的范围，替换后对比整页截图。
- PostgreSQL 要用 `setsid nohup pg_ctlcluster 18 main start` 脱离启动：在后台命令里启动的话，命令结束时整棵进程树被回收，数据库随之停掉。
- `solitudes-visual/uiux-audit.mjs <theme>` 汇总各页的小字号、文字对比度、等宽界面文字和“刚好溢出视口”的页高（深色模式的对比度结果不可信：Cactus 背景画在画布上，取不到）。

# 2.2.1 的可读性与一致性约定（已由浏览器契约测试覆盖）

- 用户让我自行取舍并“优化所有问题”后定下的做法，后续改动不要改回去：
  - Cactus 浅色有两档绿：`--color-accent`（#22a579，标题、线条、按钮底色，3.1:1）和 `--color-accent-text`（#1b7f5d，24px 以下的强调色文字，4.9:1）；深色两者都是原版 #2bbc8a。按钮底色上的字用 `--theme-accent-contrast`，不用白字。
  - Folio 的 `--accent`/`--muted` 比初版深一档（#a84b06/#6c655f）。两个主题的输入框边线用单独的变量（Cactus `--color-control-border`、Folio `--field-border`），对背景至少 3:1；分隔线仍可用浅色。
  - 界面文字不小于 12px；等宽字体只用于代码（Folio 的评论时间、标签、眉题、序号都改回正文字体 + `tabular-nums`）。
  - Cactus 不用箭头和符号做前后缀（`➤`、`→`、`←` 都去掉了；`↗` 表示新窗口、版本对比里的 `→`、原版自带的 `#` 保留），不用大写加字距的眉题（那是 Folio 的手法）；角色是名字后的彩色小字，不加框。
  - Cactus 的搜索在页头（`menu.html` 的 `.header-search`）：桌面（>1100px）页头是三列栅格（logo｜站名+导航｜搜索框），搜索框由栅格在整块高度上居中（用户明确要求居中且要自适应）；不要用绝对定位或写死的偏移，那样菜单一多就会压住链接，≤1100px 时是展开菜单后的最后一行；搜索页不重复显示。首页不再有搜索区块。用户否定过“两栏上方通栏一行搜索框”（原话：太丑、太突兀），不要再把搜索做成首页正文里的一行或一个区块。
  - Folio 首页顶栏不重复站名（`.folio-header-home`），列表页页头下只留一条线。
  - 两个主题的页面都是 `body` 纵向 flex、内容区 `flex:1`，页脚贴底；不要再写“100vh 减页脚高度”。
  - 分页在每个主题内只有一种写法：上一页 / 当前页 / 下一页，文字链接、居中；归档页多一个跳页框。
  - 截断的摘要用模板函数 `clip`（带省略号），不要用 `substr`；搜索摘要经 `searchFragmentText` 去掉 Markdown 记号。
- 后台：评论表最小宽度 900px（要放得进 1280 宽的工作区），手机上编辑器不分屏（`preview.mode: 'editor'`），页面上的“写文章”按钮只在侧栏收起时显示。

# 主题“签名层”（2026-12-03，用户反馈“两个主题太普通，没有个性又没有现代设计的舒适感”后加入）

- 每个前台主题多了一个最后加载的 `static/css/signature.css`，集中放“这个主题之所以是它”的东西；改主题个性先看这个文件，不要把这些规则散回其他样式表。
- Cactus 的签名：薄荷色“荧光笔”（当前页的导航项常亮、列表标题/链接悬停时从左划出，用 background 实现，静止时宽度为 0）、分区标题后的点线引导线、圆角方形里完整、原色显示的 logo（去掉了原版“默认灰度、悬停才上色”，那会让站长的 logo 在触屏上永远是灰的；悬停略微放大；用户提醒 logo 是站长自己换的，不一定是盆栽，不要围绕默认图案做设计）、胶囊形页头搜索框、页脚分段式明暗开关、文章页顶端 2px 阅读进度条（CSS scroll timeline，不支持的浏览器没有）。控件圆角从 2px 改为 6px。仍然不用卡片、话题不加圆角、引用保留原版的大引号。
- Folio 的签名：居中报头 + 报头下的刊期栏（“最新一期 + 最新文章日期”｜RSS｜搜索，上双线下单线）、首页导航在报头上方居中、“最近文章”带斜体序号（01–06）、头条导语用衬线大字、署名和栏目名用小型大写、标题悬停划线、正文结尾和页脚的花饰 ❦、当前导航项用强调色下划线。
- 两个主题的导航都用 `aria-current="page"` 标出当前页（菜单项链接与当前路径相等，或差一个结尾斜杠）。
- 契约测试 `each theme shows its own signature on the front page and in an article` 覆盖以上要点；“Cactus 链接静止时不画线”的测试改为允许宽度为 0 的荧光笔背景。
- 改版前的状态存了补丁：`/root/workspace/solitudes-visual/checkpoints/2.2.1-verified.patch`（想退回签名层之前可参考）。
- Folio 设了 `html { font-synthesis-style: none }`：中日韩字体没有斜体，不让浏览器硬把它们压斜；拉丁文仍用真斜体。给 Folio 加斜体样式时不必再区分语言。
- 用户问过“这是不是你认为最好的方案”，我答否并列了欠账；用户随后让我“完全按你的思路彻底优化”，于是有了下面这一轮（都有契约测试 `inner pages, the end of an article and search keep the manner of each theme` 和改写后的阅读宽度测试覆盖）：
  - **阅读栏 46rem**：两个主题的文章正文、标题、评论都在 46rem 的居中栏里（约 80 个拉丁字符或 40 个汉字一行）。这推翻了早先“Cactus 文章用满站点宽度、不为文章留空侧栏”和“Folio 阅读宽度 928px”两条约定，是用户授权后改的，不要改回去。Cactus 文章页的页脚也收进这一栏；独立页面（`page.html`）仍用站点全宽。Folio 的侧边目录从 1300px 起进右侧页边（`reading.css` 与 `reading.js` 的断点必须一致）。
  - **Cactus 内页**：页面标题后同样拉点线引导线，页内小标题用强调色小字，归档页首个年份不再画第二条线；文章末尾有“上一篇/下一篇”（书的章节仍由书的导航负责）。
  - **Cactus 窄屏搜索**：≤1100px 时页头在菜单按钮旁多一个搜索按钮（提交空表单，打开搜索页并聚焦输入框），不再藏在菜单里。
  - **Folio**：栏目页（文章、书、标签、搜索）标题居中、描述用斜体副题；顶栏有搜索图标（首页和搜索页除外），手机菜单有“搜索”；明暗开关的 aria-label/title 和手机菜单文字会写出当前状态（新增翻译 theme_auto/theme_light/theme_dark）。
  - **搜索页**：没有关键词时不显示“没有找到”（后端传 `searched`），并自动聚焦输入框。
- 更正一个我自己的误判：截图里评论头像偶尔空白不是第三方头像服务失败，而是 `loading="lazy"` 的图片在整页截图时没滚动到所以没加载（滚动后正常）。现在 Cactus 给未加载的头像留了浅色占位块。以后看到整页截图里的空头像不要再当成故障。
- 仍未做：后台主题没有参与这轮改版；真机上的悬停和动效手感没有验证；中文界面只查了首页和文章页。

# 参考博客研究（2026-12-04，用户给了一个参考博客，并要求“多看知名博客，学习什么是好博客”）

- 用户给的参考博客的特点：暖纸色背景（#f7f6f3）、有个性的正文字体（IBM Plex Sans）、文章封面图渐隐进页面、文章头信息完整（日期·作者·栏目·字数·阅读时间、标签、作者卡片）、右侧跟随滚动并高亮当前节的目录、圆角带细边的图片和代码块、首页先介绍“我是谁”（大标题 + 一句话 + 按钮 + 头像）再用卡片列出栏目。
- 实测 13 个知名博客（joshwcomeau、maggieappleton、antfu、overreacted、stripe blog、lilianweng、samwho、leerob、rauchg、gwern、simonwillison、阮一峰等）的共同点：正文 16–19px、行高 1.5–1.75、栏宽 480–810px（每行 55–84 个拉丁字符）、近黑不纯黑的墨色、白或暖灰底、标题用墨色（强调色只给链接和小标签）、h1 36–56px、h2 上方留 48px 左右；个性来自“一种选定的字体 + 一个强调色 + 一个贯穿的视觉母题（封面图/插画/页头图形）”，不是来自分散的小装饰。
- 对照结论：我们两个主题此前的改进都是在原有骨架上加细节，短板在基本面：Cactus 没有自己的字体（系统字体）、首页没有“我是谁”的开场、列表和文章头没有任何图像；Folio 正文是小号无衬线、同样没有图像。文章头都缺阅读时间/字数和作者卡片；Cactus 桌面端目录藏在浮动菜单里而不是常驻侧栏。
- 研究工具与素材：`solitudes-visual/blog-study.mjs <outDir> name=url…`（截图 + 量正文字号/行高/栏宽/每行字符），结果在 `solitudes-visual/ref/`，对照页是 `gallery-1203/reference.html`。
- 研究之后用户说“别只改基本面，直接彻底一步到位”，三个待定问题由我决定并已落地（契约测试 `a piece says how long it is and who wrote it…` 与 `the front page introduces its newest piece…` 覆盖）：
  - **标题颜色**：Cactus 的文章标题和正文内的 h1–h3 改用墨色（`--color-heading`）；站点自己的分区名、页面标题、链接和标记仍用强调色。
  - **字体**：Cactus 自带 Figtree（`static/fonts/`，两个 20KB 的 woff2，OFL 许可证同目录），由主题自己提供，不依赖字体站；只含拉丁字符，中文落到系统字体。Folio 的正文、导语、摘要、评论改用 Source Serif 4（`--font-prose`，和原有字体一起从 fonts.googleapis.cn 加载），界面标签仍用无衬线。
  - **首页开场**：我曾让 Cactus 首页把站点描述（`Conf.Site.SpaceDesc`）印成大号一句话放在最上面，上线后被用户否定（“slogan 怎么显示出来了，多突兀”）并已移除。站点描述是给搜索引擎和浏览器标签页用的，不要在页面正文里显示；首页开场只用站长自己的 hometopcontent（用户线上站点的这段内容是居中的自定义 HTML）。
- 同一轮加入的内容：
  - 后端模板函数 `readingMinutes` / `readingWords`（`pkg/content.ReadingStats`，中日韩按字、拉丁按词，始终按公开文本计算，避免向匿名读者泄露隐藏片段的长度）。
  - 封面图 = 文章正文里的第一张图（已有的 `firstImage`）；没有图就不出图框。Cactus 只在首页“最新一篇”的导读里用；Folio 用在头条和各列表的缩略图。Folio 头条有图时右栏推荐从 2 篇增到 4 篇以保持两栏齐平。
  - 两个主题的文章头有阅读时间和字数，文末有作者卡片（头像、昵称、简介）。Cactus 署名前有头像，桌面端目录用点线脊和荧光笔标出当前小节。
- 基准夹具里 `visual-editor-post` 的正文末尾加了一张 `/logo.png`，用来测缩略图；其他用例会发布新文章把它挤出首页，所以缩略图的断言在归档页上做。
- 评审截图工具 `shots.mjs` 现在会先把整页滚一遍再截图，否则懒加载的图片和头像在整页截图里是空的。演示用的封面图和作者简介在 `rich-seed.sql` 末尾（图片来自 picsum.photos，仅用于评审）。

# 用真实中文内容检查 Folio 后的约定（2026-12-04 起，用户把线上站点换成 Folio 后让我看；Folio 2.2.2–2.2.3）

- 夹具是英文的，很多问题只在中文内容里出现；改 Folio 的首页、列表、页脚后要用线上页面叠加本地 `signature.css` 看一遍（同 Cactus 的做法）。
- **数字用等高数字**：标题字体 Cormorant Garamond 默认是旧式数字，夹在汉字里像小写字母（“10k”“1年”看成“ıok”“ı年”）。`signature.css` 用 `*, *::before, *::after { font-feature-settings: "lnum" 1 !important }`；必须写在每个元素上，因为主题大量用 `font:` 简写，它会把元素自己的 `font-feature-settings` 和 `font-variant-numeric` 重置掉，只设在 html 上会失效。Folio 里不要再另用 `font-feature-settings`（会被这条盖掉），等宽数字继续用 `font-variant-numeric`。
- **头条导语按行数截断**：摘要按字符数截（240），汉字宽度是拉丁字母的两倍，手机上曾排到 12 行。现在手机 4 行、≥768px 6 行（`-webkit-line-clamp`）。
- **页脚菜单里站长自己的元素不继承主题的字距和大写**：`.folio-footer-right a > *` 重置 `letter-spacing`/`text-transform`，菜单项间距 1.5rem（用户的订阅人数徽标曾被字距撑出边框、压到旁边的图标）。
- **列表缩略图只在首页出现**：`article_list_entry` 只有传了 `"thumb" true` 才取首图；归档、标签、搜索等列表保持纯文字（缩略图是文章原图，20 条一页会加载 20 张大图，且有图没图参差）。手机上缩略图是 4.5rem 的方块。契约测试 `a pictured piece runs with its cover on the front page, and lists elsewhere stay text`。
- **上一篇/下一篇只在同类里找**（后端 `relatedSiblingArticle`，两个主题都受影响）：文章的相邻项跳过哔哔（`Topic` 标签，标题是时间戳），哔哔的相邻项只在哔哔里找。测试 `TestPostgresSiblingArticlesStayWithinTheirKind`；建测试数据时标签要写 `RawTags`，保存时 `Tags` 会从它重建。
- **标题字体（2.2.3，用户说“内容大部分中英混杂，你自己决定”后定的）**：Folio 三种字体各司其职，定义集中在 `signature.css` 的 “Three faces, each for a job”：`--font-display`（Cormorant Garamond）只用于报头、页头 logo、斜体装饰（副题、序号、年份、页脚版权行、栏目页描述）和首字下沉；`--font-heading` = `--font-prose`（Source Serif 4）用于所有标题和正文；无衬线用于标签和操作。原因：Cormorant 的粗体笔画很细（600 和 700 几乎一样，把字重调到 700 没用），和系统宋体粗体并排时拉丁字轻一截（“Fake Work”对“工作十年”）；Source Serif 的半粗和宋体粗体轻重相当。**不要把标题改回 Cormorant**，也不要用 `:lang()` 区分文种（`<html lang>` 跟访客界面语言走，不是内容语言）。标题不加负字距（汉字不能比密排更紧）。
- **字重按级别统一**：页面自己的标题 700，栏目标题、列表标题、正文内标题 600。不要再用 500——中文字体没有这个字重，会落到常规体（“读者圈”曾是常规体而“文章”是粗体）。正文内标题原先没设字重，比段落还轻。
- **引用块不用斜体**：中文没有斜体，斜体只会让句子里的拉丁词和数字歪掉。
- **首字下沉要自己包住浮动**（`.reading-content > p:first-child { display: flow-root }`）：首段只有一行时，下沉的大字会压到后面的标题上。哔哔页（`article.folio-note`）不做首字下沉。
- **标题旁的锚点图标悬停才出现**（`@media (hover: hover)`），触屏设备保持可见。
- **归档页每条之间有分隔线和 1.1rem 上下留白**（原先行距只有 8px，摘要紧贴下一条标题）；**标签页是 4/3/2 栏的索引**，数量紧跟名称（原先两栏高行，60 个标签 2400px）。
- **没有评论时不显示“评论”标题和它上面的横线**，只留表单标题；“评论”(1.6rem/600) 比 “发表评论”(1.25rem) 高一级。
- **后端（两个主题都生效）**：
  - `noteTitle`（`router/note_title.go`，也是模板函数）：没写标题的哔哔以时间戳存为标题，显示时换成日期（“2026年11月14日 04:01”）。文章页在路由里改 `a.Title`，列表/动态/搜索/个人主页在模板里包一层。新增显示标题的位置时记得套它。
  - `tocSelfNumbered`：作者自己给标题编了号（“1. 工作台”“一、背景”“（二）”“第三章”）时目录不再加自动编号（曾出现“2.1. 1. 工作台”）。
  - “最后修改 X” 只在修改者不是作者本人时显示。
  - `searchFragmentText` 还会清掉片段首尾被截断的 Markdown 链接/图片残留（“…dcode-app) 做各种事情”“![Screenshot2026…”），只处理带省略号的那一端。
- 评审工具新增：`live-capture.mjs`（抓线上页面，可 `--overlay=<theme>` 叠加本地样式、`--append=<css>` 试方向；需 `LIVE_ORIGIN`）、`strip.mjs`（把手机长截图切成并排的几段）、`mixed-script-seed.sql`（中英混排的评审数据：自编号标题、一行开头、无标题哔哔；英文夹具看不出这些问题）。整页截图里懒加载的头像要慢慢滚才会出来，空头像先怀疑截图而不是页面。
- **Folio 报头下只放一样东西（2.2.4，用户看了线上首页后点名“副标题、自定义hero”）**：站长写了首页开场（`folio.hometopcontent`，空白视为没写）就放开场，没写才放站点描述，两者不同时出现。开场在报头内部、站名之下、刊期栏之上（`index.html`），主题只给它正文衬线体和正文墨色，不加自己的分隔线；刊期栏下面直接是文章。原先描述印在站名下、开场单独一条夹在刊期栏和头条之间：等于打了两遍招呼，手机上头条被压到首屏一半以下。这推翻了旧用例“自定义开场在报头下方”的约定（该用例已改名为 `the owner's home introduction stands under the Folio nameplate and keeps its script`，只在 `SOLITUDES_HOMETOP_FIXTURE=1` 时跑；CI 里由 `TestFolioMastheadCarriesOneLineUnderTheNameplate` 覆盖）。看线上首页时要连同站长自己的开场一起看，夹具默认没有开场。
- 预览模板改动的办法：`page.route` 拦截线上页面的 HTML，按新模板的结构改写后再配本地样式（样式叠加只能看 CSS 改动）。
- 仍未处理：独立页面（友链等）不显示页面标题是原设计，没动；首页“读者圈”在手机上按内容宽度折行（有契约测试要求 flex-wrap），没动；评论作者名、代码块配色没动。

# 提交习惯

- 用户要求：直接提交到默认分支（`master`），不要另开功能分支；一项工作的多次提交合并成一个再推送。
- 推送到 `master` 后，用户自己的线上站点很快就会跑新构建（上次推送后约一小时内页脚的构建号就变成了新提交）。所以推 `master` 等于上线：推之前本地要跑完整矩阵，改动里影响首页和页脚这类“每页都有”的部分时，要用线上页面叠加本地样式预览一遍（Playwright `page.route` 把线上的 `signature.css` 换成本地文件），因为线上的菜单、页脚项和首页介绍都是站长自定义的，和测试夹具不一样。
- Cactus 页脚：明暗开关是页脚里最高的元素，页脚上下留白 1.25rem/1.75rem，左右两部分同行时垂直居中，换行时各行相隔 .75–.9rem，手机上开关独占一行（契约测试 `the Cactus footer keeps its parts apart on every screen`）。用户的页脚菜单里有自己加的绝对定位角标（订阅人数），上方要留得出位置。


# Indie 主题与 Webmention（2026-12-12 起）

- 用户要求“按规范支持双向 Webmention，并做一套 isellsoap.net 风格的主题”。参考站的特征：全站一种衬线字体（Newsreader，主题自带 woff2）、墨色文字 + 品红下划线的链接、页头第二行是浅灰色栏目带（当前项填充品红）、各区块标题带 # 锚点、条目先一行灰色事实（日期 / 类型 / 计数）再标题、文末是“事实”分组和 Webmentions。改 Indie 时保持这些，不要改成 Cactus/Folio 的骨架。
- Indie 首页是多作者聚合页（用户纠正过：自带的“Hi, I'm the author”开场像单人博客）。默认不带开场，站长写的开场只是站点介绍，不是 h-card。参考 read.write.as：每个条目单独一行写“来自 头像 作者名”，链接到作者主页。个人主页才按个人网站首页的风格做。
- Indie 的约定（契约测试已按 indie 分支覆盖）：单栏、首页是自上而下的 “Recent …” 区块（不并排）；所有页面共用 `#main-content` 的框（宽度 = 首页，gutter 在框外）；文章正文 46rem 居中；页头第一行不换行（站名省略号截断），保证有无页头搜索框的页面起点一致；输入框边线 `--field-border` 在浅灰卡片上也要 ≥3:1。
- 接收端：`router/webmention.go`（`POST /webmention` 在 CSRF 分组之外；队列在数据库里，`runWebmentionWorker` 在 `Serve()` 启动）、协议解析在 `pkg/webmention`、后台管理 `/admin/webmentions`。隐藏用 is_spam 保留行，来源再次通知不会恢复显示。三个主题都通过 `site/webmentions` 模板展示，外链一律走 `/r/go`。
- 发送端：`router/webmention_send.go` 读取渲染后正文里的外链，发布、修改、撤下时通知新旧所有目标（记录在 sent_webmentions）。用户选定（2026-12-13）：渲染后的 Markdown 外链（文章、首页区块、个人介绍）改为直链，方便对方验证，AGENTS.md 已按授权同步修改。评论、简介、收到的提及和机器可读内容仍走 `/r/go`。
- ActivityPub：`router/activitypub*.go` 和 `pkg/activitypub`。账号设了用户名才联邦（作者自动，读者需自己开启）。Actor id 用账号 UUID（`/ap/users/{id}`），改用户名不影响关注者。远端回复存为 comments（source=activitypub）。真实 Mastodon 互通需要公网 HTTPS，尚未在真实实例上验收。
- 给 Account 加列时，同时改 `router/identity_integration_test.go` 里 SQLite 手写的 accounts 表。不带 tag 的 `go test ./...` 和 `-tags postgres_test` 两套都要跑。
- 后台 goroutine 不要读 `solitudes.System.DB`：服务或测试释放数据库后会空指针崩溃。只写数据库队列的通知（联邦投递、Webmention 记录）在请求里同步做，只把网络发送放后台。
- 后台长测试用 `setsid nohup` 启动，否则命令会话结束时进程会被一起回收。
- 本机跑测试时不要在完整浏览器矩阵运行期间另起 Playwright（共用 test-results 目录会中断矩阵）；某次命令结束时 PostgreSQL 被一起回收过，跑长测试前先 `pg_lsclusters` 确认在线。
