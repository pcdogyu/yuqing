# 简苏舆情 Go 平台

Go 版已经从早期 `jin10` 采集骨架收敛为一套可运行的一期多服务系统，核心范围包括：

- `gateway-web`：统一入口、搜索入口与兼容跳转
- `portal-web`：SSR 门户、正式工作台页面与 legacy 下线拦截
- `auth-service`：登录、会话、API Token
- `wechat-service`：微信登录、绑定、token 与公众号回调兼容接口
- `content-service`：项目组、项目、监测规则、文章、报告、公告、反馈、任务记录、偏好、弹窗、邮件配置
- `crawler-service`：抓取执行与抓取运行记录
- `analysis-service`：总览、趋势、来源分布、关键词热点、分析刷新
- `scheduler-service`：定时触发抓取和分析刷新
- `nlp-service`：轻量标题/摘要/关键词生成

二期/三期已经把 Go 主链路和 legacy 收口推进到可运行状态；四期收尾已将剩余 legacy `proxy` / `preserve` 入口统一下线为 `410 Gone`，当前注册表为 `proxy=0`、`preserve=0`、`gone=76`、`delete=40`。

2026-06-17 起，仓库活跃运行链路已完成 Java 工程退场：根 `pom.xml`、`mvnw`、`mvnw.cmd`、`.mvn` 和 `src/main/java` 不再保留。部署、启动和验收均以 `go/` 下的 Go 服务、脚本和文档为准；Java-Go 对账记录见 [docs/java-go-cutover-report.md](docs/java-go-cutover-report.md)。

当前二期已经补出的正式接口基线：

- 搜索增强：`/api/v1/search/full`、`/api/v1/search/timely`、`/api/v1/search/full/facets`、`/api/v1/search/history`、`/api/v1/search/suggestions`、`/api/v1/search/hot-keywords`、`/api/v1/search/metadata/types`、`/api/v1/search/metadata/polymerizations`、`/api/v1/search/metadata/breadcrumbs`
- 特殊详情：`/api/v1/search/details/{id}`、`/api/v1/search/special/{kind}`、`/api/v1/search/special/{kind}/options`、`/api/v1/search/special/{kind}/details/{id}`
- 公共舆情分析：`/api/v1/public-opinion/enrich`、`/api/v1/public-opinion/analysis`
- NLP/OCR：`/api/v1/nlp/title`、`/api/v1/nlp/summarize`、`/api/v1/nlp/keywords`、`/api/v1/nlp/ocr`、`/api/v1/nlp/image`、`/api/v1/nlp/report-preview`、`/api/v1/nlp/capabilities`

## 迁移完成矩阵

状态定义：

- `完成`：已由 Go 正式接口承接，主链路不再依赖旧 Java 兼容入口。
- `兼容完成`：历史状态，表示 Go 已可承接功能但当时仍保留 legacy 路由、旧页面或旧返回格式兼容层；当前活跃入口不再使用该状态。
- `部分完成`：只有部分子能力迁移到 Go，仍有明显缺口或兼容返回未收口。
- `未完成`：仍未形成可替代旧 Java 的 Go 实现，或只完成了很小一部分。

| 模块/能力 | 状态 | 说明 |
| --- | --- | --- |
| 登录、会话、API Token | `完成` | 已由 `auth-service` 和 Go 门户主链路承接。 |
| 项目、项目组、监测规则、文章、报告 | `完成` | 基础业务 CRUD 和查询主链路已在 Go。 |
| 总览、趋势、来源分布、关键词热点 | `完成` | 基础分析接口已由 `analysis-service` 承接。 |
| 系统公告、反馈、任务记录、偏好、预警子集 | `完成` | 核心系统页能力已在 Go 主链路。 |
| 微信登录/绑定 | `完成` | 已由 `wechat-service` 和 Go 门户绑定链路承接。 |
| 邮件配置、弹窗状态 | `完成` | 已由 `content-service` 系统配置能力承接。 |
| 移动端、大屏、热点、声量、申请试用 | `完成` | 旧 `/mobile/*`、`/displayboard*`、`/volume*`、`/hot/*`、`/dist/*`、`/img/code` 已统一下线为 `410 Gone`，正式能力走 Go 门户与正式 API。 |
| 全文搜索、即时搜索、LSearch 历史筛选接口 | `完成` | 旧 `fullsearch` JSON、LSearch 顶层聚合和 `timelysearch` 入口均已下线为 `410 Gone`，正式链路走 `/articles` 与 `/api/v1/search/*`。 |
| 平台设置、公共选项、收藏/已读等操作 | `完成` | Go 已承接主闭环；`publicoption/loadInformation`、`/platform/nlp/*`、`/platform/xie/*` 等旧入口已下线为 `410 Gone`。 |
| OCR 与外部平台集成 | `完成` | OCR、图像识别、标题生成、报告预览、能力清单均由正式 Go API 承接，旧兼容平台入口已下线。 |
| Java 全量高级全文检索剩余能力 | `完成` | 高级筛选、聚合面包屑、特殊类型列表/选项/详情已补到正式 Go API，旧 `fullsearch` JSON 已下线。 |
| 复杂传播/情感/专题分析 | `完成` | 已有统一聚合查询契约，`PublicOption` 页面优先消费正式分析接口，旧分析兼容入口已下线。 |
| legacy 路由清理与兼容层收口 | `完成` | 注册表已收敛为 `proxy=0`、`preserve=0`、`gone=76`、`delete=40`；不再保留存活 legacy 业务入口。 |

详细矩阵见 [MIGRATION.md](MIGRATION.md)。

legacy 路由清单基线见 [docs/legacy-route-inventory.md](docs/legacy-route-inventory.md)。

NLP / OCR 正式接口说明见 [docs/nlp-platform-api.md](docs/nlp-platform-api.md)。

## Crypto 社媒接入

系统已支持 `crypto_x` 和 `crypto_telegram` 两个外部社媒抓取源。你可以接自己的代理层，也可以先用仓库内 mock 服务联调。
配置 `YUQING_CRYPTO_X_URL` 或 `YUQING_CRYPTO_TELEGRAM_URL` 后，`scheduler-service` 会分别启用 `crypto-x-crawl`、`crypto-telegram-crawl` 定时任务；未配置 URL 时任务会保留在 `/api/v1/scheduler/jobs` 但处于 disabled 状态。

## Crypto 新闻源

`/crypto` 也会抓取新闻证据源：

- `foresight_newsflash`：默认 `YUQING_FORESIGHT_NEWSFLASH_URL=https://foresightnews.pro/news`，scheduler 任务为 `foresight-newsflash-crawl`，默认间隔 `120s`。
- `coindesk_zh_latest`：默认 `YUQING_COINDESK_ZH_LATEST_URL=https://www.coindesk.com/zh/latest-crypto-news`，scheduler 任务为 `coindesk-zh-latest-crawl`，默认间隔 `300s`。
- `panews_newsflash`：默认 `YUQING_PANEWS_NEWSFLASH_URL=https://www.panewslab.com/rss.xml?lang=zh&type=NEWS`，scheduler 任务为 `panews-newsflash-crawl`，默认间隔 `120s`。

这两个源默认启用；如果需要禁用，把对应 URL 环境变量显式设为空。手动触发：

```powershell
Invoke-WebRequest -Method Post "http://127.0.0.1:8083/api/v1/admin/tasks/crawl?source_type=foresight_newsflash" -Headers @{"X-Service-Token"="stonedt-internal-token"}
Invoke-WebRequest -Method Post "http://127.0.0.1:8083/api/v1/admin/tasks/crawl?source_type=coindesk_zh_latest" -Headers @{"X-Service-Token"="stonedt-internal-token"}
Invoke-WebRequest -Method Post "http://127.0.0.1:8083/api/v1/admin/tasks/crawl?source_type=panews_newsflash" -Headers @{"X-Service-Token"="stonedt-internal-token"}
```

## A 股推荐调度

消息回测在北京时间 15:05 刷新。任务 `a-stock-backtest-close-repair` 在 16:20、20:20 和次日 07:20 按交易日历复核已收盘的日线，覆盖最近八个入场交易日，包含晚间推荐次日入场及两天的延迟补录期。仅更新已有推荐的回测数据，分别处理资金过滤开关。缺失行情时保留已存值、记录任务失败，其余窗口继续处理。收盘复核的时间可用 `YUQING_SCHEDULER_A_STOCK_BACKTEST_CLOSE_REPAIR_CRON` 覆盖。

A 股策略工作台 `/a-stock` 默认按 `Asia/Shanghai` 增加 A 股新闻和推荐任务：`a-stock-morning-news-crawl` 每日 `09:05` 预抓上午 `08:00-09:26:59` 财经新闻；上午 `a-stock-morning-recommendation-preview` 每日 `09:27` 生成盘前快照并触发弹窗、`a-stock-morning-recommendation` 每日 `09:32` 做开盘后补全；下午 `a-stock-afternoon-recommendation-preview` 每日 `12:57` 生成盘前快照并触发弹窗、`a-stock-afternoon-recommendation` 每日 `13:02` 做开盘后补全。盘前生成使用 `phase=preopen`：上午窗口 `08:00-09:26:59` 标记生成点 `09:27`，下午窗口 `09:30-12:56:59` 标记生成点 `12:57`；补全使用默认 `phase=final`：上午按 `08:00-09:24` 与 `08:00-09:30` 两个快照合并去重，下午按 `09:30-13:00` 单窗口生成，并过滤当天上午已推荐股票。A 股新闻和推荐任务会触发 `flash`、`headline`、`jin10_full`、`eastmoney_kuaixun`、`wallstreetcn_a_stock`、`cls_telegraph`、`sina_finance_7x24` 新闻源，可用对应 `YUQING_SCHEDULER_<JOB_NAME>_CRON` 覆盖执行时间。

集合竞价页面 `/a-stock/auction` 展示全市场 A 股集合竞价金额。`run.bat` 默认构建并启动仓库内 AKShare 适配服务 `bin\akshare-service.exe`，地址为 `http://127.0.0.1:8087`，并自动设置 `YUQING_ASTOCK_AUCTION_URL` 和 `YUQING_ASTOCK_HOLDING_URL`。`a-stock-auction-crawl` 会在每日 `09:20:00`、`09:25:00`、`09:29:59` 抓取 `/api/a-stock/auction?date=YYYY-MM-DD` 并通过 content-service 分别写入 `0920`、`0925`、`0929` 快照；生产建议使用 PostgreSQL 配置。可用 `YUQING_SCHEDULER_A_STOCK_AUCTION_CRAWL_CRON` 覆盖执行时间。若最终快照定时任务漏抓，门户“获取最新交易日集合竞价金额”会调用 scheduler 的 latest 接口，不带日期请求 AKShare 适配服务并按 `0929` 快照写库；更早历史交易日仍依赖过去抓取形成的本地缓存或业务库记录。

机构持仓页面 `/a-stock/holdings` 的“回补近一年全市场”按钮会触发 scheduler 的 `/api/v1/scheduler/a-stock/holdings/backfill`，不带股票代码时按最近 4 个报告期抓取全市场持仓。回补按报告期分批入库，scheduler 最多同时抓取 2 个报告期；AKShare 适配服务单个报告期最多并发 6 个东方财富持仓组合接口。AKShare 适配服务提供 `/api/a-stock/holdings?period=YYYYMMDD&code=002230`，其中 `code` 可选；全市场抓取优先读取东方财富十大股东/十大流通股东，单股回补会叠加新浪机构持股和基金持股。持仓回补会同步保存基金季报公告索引，适配服务可通过 `/api/a-stock/holding-reports?period=YYYYMMDD` 单独检查报告元数据。页面信号按当前报告期与上一报告期对比，区分新进、退出披露名单、增持、减持；退出披露名单表示“上期披露、本期未披露”，不直接等同确认清仓。

AKShare 集合竞价服务可单独启动和检查：

```powershell
cd D:\yuqing\go
python -m pip install -r .\requirements-akshare.txt
go run .\cmd\akshare-service --host 127.0.0.1 --port 8087
Invoke-RestMethod "http://127.0.0.1:8087/healthz"
Invoke-RestMethod "http://127.0.0.1:8087/api/a-stock/auction?date=2026-06-17&code=002230"
Invoke-RestMethod "http://127.0.0.1:8087/api/a-stock/holdings?period=20260331&code=002230"
Invoke-RestMethod "http://127.0.0.1:8087/api/a-stock/holding-reports?period=20260331"
```

如果服务器未把 Python 加入 `PATH`，可以在启动前指定解释器路径：

```powershell
$env:YUQING_AKSHARE_PYTHON = "C:\Users\Administrator\AppData\Local\Programs\Python\Python312\python.exe"
.\run.bat
```

未安装 Python 或 AKShare 依赖安装失败时，`run.bat` 会跳过本地 AKShare 适配服务并继续启动 Go 主系统；默认集合竞价任务会保持未配置状态，安装 Python 后重新运行即可启用。

`akshare-service` 使用 Python/AKShare 作为底层数据源。若需要生成独立 exe，可执行 `go build -o .\bin\akshare-service.exe .\cmd\akshare-service`，再运行 `.\bin\akshare-service.exe --host 127.0.0.1 --port 8087`。`wechat-service` 默认使用 `8088`，`run.bat` 会同时构建并启动 `bin\wechat-service.exe`。

适配服务全市场抓取时使用 AKShare `stock_zh_a_spot_em` 一次性读取东财沪深京 A 股行情，适合 scheduler 在三个集合竞价采集点触发后入库；传入 `code=` 单股排查时使用 `stock_zh_a_hist_pre_min_em` 读取盘前分钟数据，并优先把 09:26 历史分钟行转换为系统的 `09:25` 快照，缺少 09:26 时回退到 09:25 附近数据。AKShare 盘前分钟接口只返回最近交易日数据，服务会缓存成功抓到的日期；未指定日期时服务会通过 AKShare 交易日历识别最新交易日并允许补抓，历史日期如果本地无可用缓存，将返回 422 并给出无法实时回抓的说明。

快速联调：

```powershell
cd D:\yuqing\go
powershell -ExecutionPolicy Bypass -File .\scripts\mock-crypto-social.ps1
```

另开一个终端配置：

```powershell
$env:YUQING_CRYPTO_X_URL = "http://127.0.0.1:19090/mock/x"
$env:YUQING_CRYPTO_TELEGRAM_URL = "http://127.0.0.1:19090/mock/telegram"
$env:YUQING_CRYPTO_X_INTERVAL_SEC = "90"
$env:YUQING_CRYPTO_TELEGRAM_INTERVAL_SEC = "90"
```

然后启动 `worker` 或直接调用：

```powershell
Invoke-WebRequest -Method Post "http://127.0.0.1:8083/api/v1/admin/tasks/crawl?source_type=crypto_x" -Headers @{"X-Service-Token"="stonedt-internal-token"}
Invoke-WebRequest -Method Post "http://127.0.0.1:8083/api/v1/admin/tasks/crawl?source_type=crypto_telegram" -Headers @{"X-Service-Token"="stonedt-internal-token"}
```

联调完成后可打开：

```text
http://127.0.0.1/crypto?pair=eth
```

页面会显示 ETH/USDT 的价格、相关新闻、社媒证据和空态诊断；如无证据，可直接在页面触发 X/Telegram 抓取或刷新分析。
页面也可直接触发 Foresight、CoinDesk 中文与 PANews 抓取。

对接字段和返回格式说明见 [docs/crypto-social-proxy.md](docs/crypto-social-proxy.md)。

## 默认端口

- `gateway-web`: `8079`
- `auth-service`: `8081`
- `wechat-service`: `8088`
- `akshare-service`: `8087`（`run.bat` 默认用于集合竞价）
- `content-service`: `8082`
- `crawler-service`: `8083`
- `analysis-service`: `8084`
- `nlp-service`: `8085`
- `scheduler-service`: `8086`

`gateway-web` 支持同时监听多个入口：默认业务 HTTP 入口是 `:8079,:80`；配置 `YUQING_GATEWAY_TLS_CERT_FILE` 和 `YUQING_GATEWAY_TLS_KEY_FILE` 后，会启用 `YUQING_GATEWAY_TLS_ADDR`（默认 `:443`）的 HTTPS listener，并在 `YUQING_GATEWAY_REDIRECT_ADDR`（默认 `:80`）上把 HTTP 请求跳转到 HTTPS，此时默认业务 HTTP 入口保留 `:8079`。`YUQING_GATEWAY_HTTP_ADDRS` 可用逗号分隔配置多个业务 HTTP 监听地址。

## 数据

- 主数据库：默认 SQLite，可在 `/system?section=database` 切换到 PostgreSQL
- 默认 SQLite 路径：`go/data/yuqing.db`
- PostgreSQL 切换按钮会保存 `go/data/database-config.json` 并自动重启全部服务；重启后业务 Store 按 `YUQING_DB_DRIVER` 选择 SQLite 或 PostgreSQL
- 默认管理员：`admin / admin123`

## 启动

Windows PowerShell:

```powershell
cd D:\yuqing\go
go run .\cmd\auth-service
go run .\cmd\wechat-service
go run .\cmd\content-service
go run .\cmd\crawler-service
go run .\cmd\analysis-service
go run .\cmd\nlp-service
go run .\cmd\gateway-web
go run .\cmd\scheduler-service
```

生产化脚本：

```powershell
.\scripts\start-all.ps1
.\scripts\health-check.ps1
.\scripts\smoke-test.ps1
.\scripts\reconcile-production.ps1
.\scripts\backup-sqlite.ps1
.\scripts\restore-sqlite.ps1
.\scripts\release-check.ps1
.\scripts\stop-all.ps1
```

或者直接运行：

```powershell
.\run.bat
```

浏览器打开：

```text
http://127.0.0.1
```

## 关键接口

- `POST /api/v1/auth/login`
- `GET|POST|PUT|DELETE /api/v1/project-groups`
- `GET|POST|PUT|DELETE /api/v1/projects`
- `GET|POST|PUT|DELETE /api/v1/monitor-rules`
- `GET /api/v1/articles`
- `GET /api/v1/articles/{id}`
- `GET /api/v1/articles/{id}/related`
- `GET /api/v1/search/articles`
- `GET /api/v1/search/full`
- `GET /api/v1/search/timely`
- `GET /api/v1/search/full/facets`
- `GET /api/v1/search/history`
- `GET /api/v1/search/suggestions`
- `GET /api/v1/search/hot-keywords`
- `GET /api/v1/search/metadata/types`
- `GET /api/v1/search/metadata/polymerizations`
- `GET /api/v1/search/metadata/breadcrumbs`
- `GET /api/v1/search/details/{id}`
- `GET /api/v1/search/special/{kind}`
- `GET /api/v1/search/special/{kind}/options`
- `GET /api/v1/search/special/{kind}/details/{id}`
- `GET /api/v1/analysis/overview`
- `GET /api/v1/analysis/trends`
- `GET /api/v1/analysis/sources`
- `GET /api/v1/public-opinion/analysis`
- `GET /api/v1/public-opinion/enrich`
- `GET|POST /api/v1/reports`
- `GET /api/v1/reports/{id}`
- `GET /api/v1/system/notices`
- `POST /api/v1/system/feedback`
- `GET /api/v1/system/task-runs`
- `GET /api/v1/system/audit-logs`
- `GET /api/v1/system/operations`
- `GET /api/v1/system/alerts`
- `GET /api/v1/scheduler/jobs`
- `POST /api/v1/scheduler/jobs/{name}/run`
- `POST /api/v1/admin/tasks/crawl`
- `GET /api/v1/admin/tasks/crawl/runs`
- `POST /api/v1/admin/tasks/analysis/refresh`
- `GET /api/v1/crypto/social`
- `GET /api/v1/crypto/insights`
- `POST /api/v1/nlp/title`
- `POST /api/v1/nlp/summarize`
- `POST /api/v1/nlp/keywords`
- `POST /api/v1/nlp/ocr`
- `POST /api/v1/nlp/image`
- `POST /api/v1/nlp/report-preview`
- `GET /api/v1/nlp/capabilities`

## 已完成的一期范围

- 账号登录、会话守卫、API Token
- 项目组/项目/监测规则的基础 CRUD API
- 文章列表、详情、相关文章、FTS 搜索
- 按监测规则把抓取结果关联到项目
- 总览、趋势、来源分布、关键词热点
- 报告生成与详情查看
- 系统公告、反馈、任务记录页面
- Windows 启动脚本和多服务入口

## 四期核心完成范围

- `scheduler-service` 已提供统一任务注册表、健康检查、任务列表和手动触发接口。
- `GET /api/v1/scheduler/jobs` 已返回 Java Quartz 对应关系、cron 描述、下次执行时间和最近运行结果。
- Quartz 等价任务已覆盖抓取、分析、PublicOption 预热、预警扫描、报表、声量、热点、微信二维码清理和微信每日推送。
- `content-service` 已增加 HTTP 审计 middleware，操作日志写入 `audit_logs` 并脱敏 query 中的 token/password/secret/key。
- 外部 HTTP 调用已在 scheduler 侧增加超时和重试，失败写入 `task_runs`，不拖垮后台循环。
- `/system?section=operations` 已提供服务健康、scheduler、失败任务、审计、抓取健康和 legacy 注册表视图。
- Windows PowerShell 已补齐启动、停止、健康检查、SQLite 备份校验、生产对账和 smoke test 脚本。
- 四期收尾已把剩余旧入口统一下线：`/timelysearch/*`、`/platform/nlp/*`、`/platform/xie/*`、`/mobile/*`、`/displayboard*`、`/volume*`、`/hot/*`、`/dist/*`、`/img/code` 均返回 `410 Gone`。

## 后续深化

- 五期已把 scheduler 实际触发切到 Java Quartz cron 等价调度，`next_run_at` 由 cron 表达式计算。
- 五期已新增上线验收闭环：`/api/v1/system/operations`、`/api/v1/system/alerts`、baseline 对账、备份恢复演练和 `release-check.ps1`。
- Java 原系统直接数据差异对账通过 `ops-check --baseline` 接收导出的 JSON/CSV 基线；五期二批已支持 Java 领域名映射和恢复库表计数一致性检查。
- 五期三批已统一外部 HTTP 重试策略，支持 `YUQING_EXTERNAL_RETRY_COUNT`、`YUQING_EXTERNAL_RETRY_WAIT_MS` 和 `YUQING_CRYPTO_SOCIAL_RATE_LIMIT_MS`。
- 五期四批已深化 operations/alerts：统一返回 scheduler 摘要、连续失败任务、审计新鲜度、legacy 410 探测、外部集成健康和备份年龄。
- 五期五批已将 `release-check.ps1` 收口为纯 JSON 发布验收报告；`ready=true` 才视为上线验收通过，可通过 `-OutputPath` 保存报告。备份脚本复制前会执行 WAL checkpoint，停止脚本会清理 `go run` 留下的服务子进程。

说明：具体模块状态以 [MIGRATION.md](MIGRATION.md) 的详细矩阵为准。
