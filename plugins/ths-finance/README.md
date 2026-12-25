# ths-finance：同花顺金融数据插件

同花顺数据请求和日线缓存下载始终直连，不使用海外代理或系统代理。

把[同花顺金融数据 API](https://github.com/Hithink-Tech-Org/Financial-API) 接进 market-thermometer。插件用协议 v2，同时承担两个角色：

- `dataset_source`：涨停池、跌停池、炸板池、连板天梯、涨停统计、异动原因、同花顺板块与成分、财报、财务指标；
- `stock_source`：全市场日线 Parquet 缓存，只给宿主做日线交叉核对和补缺，不排进日线主源。

**数据由同花顺金融数据 API 提供。** 宿主展示这些数据时，要在数据块底部标注“数据由同花顺金融数据 API 提供 · 数据时间 xx”。

## 配置

| 字段 | 说明 |
|---|---|
| `api_key` | 必填，secret。主人用同花顺账号在 <https://fuyao.aicubes.cn/admin/> 申请，在主程序“系统 → 插件 → 同花顺金融数据 → 配置”里填写。不填时插件不发任何请求 |
| `rate_per_sec` | 全局令牌桶，每秒请求数，留空为 2（取值 0.2–10） |
| `bars_cache` | 日线缓存开关，留空为开启。开启后，主程序第一次请求日线时开始下载 |
| `cache_dir` | 缓存目录，留空时用 `data/plugin-cache/ths-finance/`（见下文“缓存目录”） |

宿主下发的 `_http_proxy`（主程序的代理设置）会被采用。请求头用通用浏览器 UA，不带主人的任何个人信息。

## 状态与错误码

| 情况 | 插件行为 |
|---|---|
| 没填 Key | `health.check` 报 `not_configured`，并附申请地址；`dataset.*`、`stocks.*` 都回 `-32001`。宿主整块隐藏同花顺模块（首页照旧是“盘中异动”），插件页卡片提示填写 Key |
| `0` | 成功 |
| `1001`–`1004` 参数错误 | `-32602` |
| `2001` 未认证 | `-32001`。Key 要重填，宿主侧这个状态会一直保持到改配置 |
| `2002` / `2003` / `2004` 无权限 | `-32002`，`data.capability` 是数据集 ID（日线 dump 是 `stocks.barsBatch`）。宿主按数据集隐藏模块，24 小时后再试；`health.check` 的 `unauthorized` 同步列出。`2003` 也可能是 Key 失效，为了不让整个插件一直被宿主隐藏，按单项未授权处理 |
| `3001` 标的不存在 | `-32000`。财报批量接口返回 3001 时，当作这批代码没有数据 |
| `3002` / `4040` 数据尚未准备 | `-32000`，提示稍后再查。不回空行，免得被读成“今天 0 只涨停” |
| `3004` 资产类型不支持 | `-32004` |
| `4001` 或 HTTP 429 限流 | 插件内按 1、2、4 秒退避，最多重试 3 次；还不行就冷却 10 分钟，回 `-32029`（`retryAfterSec` 为剩余秒数），冷却期内不发请求 |
| `5001`–`5003`、5xx、网络错误、响应不是 JSON | `-32003`。由宿主按 1、3、10 秒退避，插件内部不再重试 |

单次 JSON 请求 8 秒超时：宿主一次调用总共 60 秒（插件只有一个工作进程，排队等待也算在内），遇到 `-32003` 时在里面最多试 4 次、退避 1+3+10 秒，8 秒时 4 次尝试加退避最多 46 秒（T3 实测正常 0.15–0.6 秒，上游 504 约 6 秒返回）。

所有错误信息都带同花顺的请求标识（`request_id`），方便排查，不带 Key。每次失败、每次被限流都在插件页的日志里记一行（接口路径、HTTP 状态或业务码、请求标识，不带查询参数和地址）。上游统计并入 `health.check` 的 `upstreams`：同花顺的业务错误都是 HTTP 200，插件把 4001 记为 429，2001–2004 记为 403，5xxx 记为 503。只因某项能力未授权（403）不算 `down`。

## 数据集

行结构以宿主的 `sdk/schema/datasets.json` 为准。上游字段是 `null` 时直接不写，不补 0；拿不到宿主必填字段（代码、日期等）的行整行丢掉。代码一律是 6 位，请求上游时自动补后缀：92/4/8 开头为北交所，6/5/9 开头为上交所，其余为深交所。

| 数据集 | history | 怎么取 | 上游接口与说明 |
|---|---|---|---|
| `cn.limit_up_pool` 涨停池 | date | `date`（省略为上海时间今天），`cursor` 为页码，每页 200 | `special-data/limit-up-pool`，始终显式传 `date_ms`（上海零点）。行日期用请求的日期 |
| `cn.limit_down_pool` 跌停池 | date | 同上 | `limit-down-pool` |
| `cn.limit_break_pool` 炸板池 | date | 同上 | `limit-break-pool`。上游 `turnover` 是成交额，映射到 `amount`；`turnover_ratio_pct` 是换手率，映射到 `turnover` |
| `cn.limit_ladder` 连板天梯 | date | `date` 或 `from`/`to` 过滤，不带时返回全部 | `limit-up-ladder`，上游固定只给最近 30 个交易日、每个板位最多 4 只 |
| `cn.limit_stats` 涨停统计 | date | `date`（一年内） | `limit-up-statistics`。上游对非交易日回退到最近交易日，这种情况下返回空行。上游没有跌停数和单一晋级率，`limitDown`、`promotionRate` 不填；各档晋级率在 `promotion2/3/4/5Plus` |
| `cn.anomaly_reason` 异动原因 | range | ① 省略 `date` 或 `date` 为今天：当天全市场，`params.tags` 可按标签过滤（如 `LIMIT_UP,SHARP_FALL`）；② `params.codes`（逗号分隔，最多 50 个）：这些股票当天的异动；③ `params.code` 加 `from`/`to`（或 `date`）：个股区间，插件按 3 天一段用 `cursor` 翻页 | ①② `special-data/anomaly-analysis-list` / `-stock`；③ `news/anomaly/analysis`。全市场区间接口不返回股票代码，所以过去日期且不带 `params.code` 时回 `-32004` |
| `cn.board_list` 同花顺板块 | none | 不带参数时按概念、行业、区域、特色四类各一页，用 `cursor` 翻页；`params.category`（`concept`/`industry`/`region`/`style`）只取一类 | `a-share-index/catalog/ths-index-list`。`boardId` 是同花顺代码原样，如 `886042.TI` |
| `cn.board_members` 板块成分 | none | `params.boardId` 必填 | `a-share-index/constituents/ths-stock-list`，上游一次返回全部，只有当前成分，没有历史 |
| `cn.financials` 财报 | range | `params.codes` 必填（每页最多 10 个，用 `cursor` 翻页），`params.period` 为 `annual`（默认）或 `quarterly`；带 `params.limit`（1–20，默认 4）是最近 N 期，带 `from`/`to` 是按报告期区间（最长 10 年） | 三张表的 `*-batch` 接口各调一次，按“代码 + 报告期末”合并成一行 |
| `cn.financial_indicators` 财务指标 | none | `params.code` 加 `params.report`（如 `2025-1`），或用季末日期作 `date` | `financials/indicators`。百分比按百分数给（`89.12` 表示 89.12%），值为 `null` 的指标不写 |

涨停原因、异动原因是第三方文本。宿主进模型前要放进不可信分隔块，前端照旧按纯文本渲染。

## 日线缓存（stock_source）

- `stocks.barsBatch` 和 `stocks.bars` 只读本地缓存，不逐只请求同花顺。`stocks.list` 回 `-32004`（不提供证券清单）。
- 三份 Market Dumps 都是 Parquet，用纯 Go 库 [parquet-go](https://github.com/parquet-go/parquet-go) 解析，`CGO_ENABLED=0` 可编译：
  - `daily-k`：全市场 10 年未复权日 K，约 945 万行。下载后流式转成 64 个按代码分片的定长记录文件，转完删掉原始 Parquet，内存占用与总行数无关。
  - `daily-k-10d`：最近 10 个交易日，约 25 万行，整份读进内存，覆盖全量里同一天的记录。
  - `adjustment-factors`：全部复权事件，约 5 万行，整份读进内存。
- 刷新规则（后台进行，不阻塞宿主调用）：复权事件超过 20 小时重新拉；增量每天上海时间 18:00 之后拉一次；全量的最后一天早于增量的第一天（中间有缺口）时重新下载全量。失败后 30 分钟内不重试，`health.check` 的说明里写明原因。
- 宿主单次调用 60 秒超时，所以下载都在后台做。缓存没就绪时，`barsBatch` 省略全部代码，宿主会逐只走其他源；`stocks.bars` 回普通错误（`-32000`），不会让宿主冷却整个插件。缓存里完全没有的代码回 `{"error": ...}`。
- 除权乘数按交易所公式计算，与宿主 tdx / tencent 口径一致：参考价 = (前收 − 每股派现 + 配股比例 × 配股价) ÷ (1 + 每股送转 + 配股比例)，乘数 = 前收 ÷ 参考价。除权事件计入其后第一个交易日。没有复权事件时不出数，不用乘数 1 冒充。
- 只保留有成交的交易日：成交量为 0 的停牌日去掉。开高低、成交量、成交额都齐全的日子才出 `ext`，缺失的不补 0。
- 预签名下载地址约 5 分钟有效，只在内存里用：不写日志，不进错误信息，不落盘；下载请求不带 `X-api-key`。过期（HTTP 403）时重新签名一次。

### 缓存目录

宿主目前没有把缓存目录传给插件，插件从工作目录推算：安装目录是 `data/plugins/<插件ID>/<版本>/`，所以缓存放在 `data/plugin-cache/ths-finance/`。推算不出来时退回安装目录下的 `plugin-cache/`，这个目录在升级、回滚时会被删掉。卸载插件不会删除缓存目录。全量缓存实测 401MB（2026-12-18：1,046 万行 × 40 字节，2016-12-19 起），下载期间还要临时多占一份原始 Parquet（约 150MB）的空间；从签名到就绪约 1 分钟。

## 真 Key 核实结果（T3，2026-12-18）

详见主仓库 `docs/ux-review/2026-12-18-ths-verify.md`。要点：

- 宿主用到的接口（三个涨跌停池、天梯、涨停统计、当日与个股区间异动原因、板块列表与成分、三个 dump）全部可用，没有出现 2004 / 3004。财报、财务指标没有经宿主调用过。
- 涨停 / 炸板 / 跌停池和异动原因是实时状态，盘中每 5 分钟一轮都在变；响应里的 `timestamp` 就是应答时刻。
- 经宿主最高约 6.5 次/秒、持续约 10 秒，没有触发 4001；默认 2 次/秒不变。
- 上午出现过一阵 HTTP 504（约 6 秒返回），所以单次超时改为 8 秒、失败记日志。
- 全量 Parquet 可以直接按列名读出（1,046 万行）；随机 100 只股票近一年与主程序本地日线收盘价、除权乘数 0 差异。
- 连板天梯的日期上游实际给的是 `2026-12-18` 这种带横杠的写法（文档示例是 `20250620`），0.1.2 及以前因此解析出 0 行；0.1.3 起两种都认。请求的那天没有数据时，插件仍会记一行诊断日志。
- `daily-k-10d` 当天的增量在 15:02 到 18:32 之间发布（15:02 只到前一天，18:32 已含当天），`refreshHour = 18` 不改。

还没核实清楚的：

- `per_share_bonus` 是否含转增、配股列是否存在（核对没有发现除权乘数差异，但样本里不一定有转增和配股）。
- 区间异动接口带 `thscode` 时是否只返回这只股票（宿主侧另有过滤）。

## 开发

```sh
gofmt -l . && go build ./... && go vet ./plugins/ths-finance/
go run ./plugins/ths-finance/testdata/gen        # 重新生成 Parquet 小样本
```

契约测试只连 `httptest` 假服务，不需要也不允许使用真实 Key。假响应取自官方文档示例，来源见 `testdata/README.md`。
