# us-market：美股行情插件

`market_source`（协议 v2），市场 `US`。提供：

| 方法 | 能力 | 说明 |
|---|---|---|
| `market.meta` | `meta` | 美东时区、USD、盘前 04:00–09:30 / 常规 09:30–16:00 / 盘后 16:00–20:00、1 股起买、最小价位（≥1 美元 0.01，<1 美元 0.0001）、无涨跌停、当天可卖、`colorConvention: green_up`（美股惯例，宿主可按全站设置覆盖） |
| `market.calendar` | `calendar` | NYSE 规则日历（节假日、周末顺延、13:00 提前收盘）+ 2000 年以来的临时休市；单次最多 1200 天 |
| `securities.list` | `securities` | 纳斯达克官方目录（`nasdaqlisted.txt` + `otherlisted.txt`，每 12 小时最多拉一次）+ 5 个主要指数，每页 5000 条 |
| `securities.search` | `search` | 代码精确 > 代码前缀 > 中文名 > 英文名；含中文或本地结果不够时问腾讯 smartbox（缓存 10 分钟） |
| `quotes.snapshot` | `quotes` | 主备路由 + 三方比对，见下文；`maxBatch` 50 |
| `bars.daily` | `bars.daily` | `none`（不复权）/ `forward`（前复权，拆股 + 分红）；`backward` 回 -32004 |
| `bars.intraday` | `bars.intraday` | 1m / 5m / 15m / 30m / 60m，时间是该根开始时刻的 Unix 毫秒 |
| `corporate.actions` | `actions` | 拆股（`split` = 新股数 / 旧股数）与现金分红（每股美元） |
| `fundamentals.snapshot` | `fundamentals` | 总市值（美元）、市盈率、市净率、股息率（**百分数**，0.33 表示 0.33%），腾讯口径 |
| `events.upcoming` | `events` | 0.2 起。下次财报日（美东日期）、是否预估、盘前 / 盘后，Yahoo `quoteSummary`，批量，见下文 |
| `estimates.snapshot` | `estimates` | 0.2 起。本财季 EPS 与营收一致预期、当月评级分布、目标价，Yahoo `quoteSummary`，批量 |
| `news.list` | `news` | 0.2 起。个股中文资讯，腾讯，**按名称关键词匹配**，插件不过滤，原样交回 |
| `financials.quarterly` | `financials` | 0.2 起。单季与全年的营收、归母净利、同比、EPS、ROE、毛利率，东财美股 F10 |

数据都来自免费公开接口，**不是交易所授权数据**，可能延迟、中断或改版；`health.check` 的 `message` 里写明了这一点。

## 代码写法

- 宿主统一写法：大写代码，类股用点号（`BRK.B`）。回包里的 `symbol` 原样用宿主传来的写法。
- 主要指数：宿主协议的代码首字符不能是 `^`，所以用行业通用代码 `SPX`（标普500）、`NDX`（纳斯达克100）、`DJI`（道琼斯）、`IXIC`（纳斯达克综合）、`SOX`（费城半导体），`type: index`、`exchange: INDEX`。输入也接受 Yahoo 写法 `^GSPC` 等。
- 换算表（2026-12-17 美股盘中在测试机实测确认）：

  | 统一写法 | 交易所 | 东财 secid | 腾讯报价 | 腾讯 K 线 | Yahoo |
  |---|---|---|---|---|---|
  | `AAPL` | NASDAQ | `105.AAPL` | `usAAPL` | `usAAPL.OQ` | `AAPL` |
  | `BABA` | NYSE | `106.BABA` | `usBABA` | `usBABA.N` | `BABA` |
  | `BRK.B` | NYSE | `106.BRK_B` | `usBRK.B` | `usBRK.B.N` | `BRK-B` |
  | `SPY`、`KWEB` | NYSE Arca | `107.SPY` | `usSPY` | `usSPY.AM` | `SPY` |
  | `ACU` | NYSE American | `107.ACU` | `usACU` | `usACU.AM` | `ACU` |
  | `AAAU` | Cboe BZX | `107.AAAU` | `usAAAU` | `usAAAU.AM` | `AAAU` |
  | `SPX` | 指数 | `100.SPX` | `usINX` | — | `^GSPC` |
  | `NDX` | 指数 | `100.NDX100` | `usNDX` | — | `^NDX` |
  | `DJI` | 指数 | `100.DJIA` | `usDJI` | — | `^DJI` |
  | `IXIC` | 指数 | `100.NDX`（东财的 NDX 实为综合指数） | `usIXIC` | — | `^IXIC` |
  | `SOX` | 指数 | 无 | 无（`usSOX` 无数据） | — | `^SOX` |

  NYSE American、NYSE Arca、Cboe BZX 在东财都是 `107`、在腾讯都是 `.AM`。交易所来自官方目录；目录还没拉到时，从腾讯批量报价的带后缀代码（`AAPL.OQ`）或东财回包的 `f13` 学到，东财批量报价也可以三个前缀一起试。

## 报价路由与“延迟”判断

| 场景 | 主 | 备 | 最后 |
|---|---|---|---|
| 批量（自选、指数，2 只以上） | 腾讯 `qt.gtimg.cn` | 东财 `push2delay` | Yahoo 逐只（最多 5 只） |
| 单只（看盘页当前那一只） | Yahoo chart | 东财 | 腾讯 |

- `session`：只有常规时段为 `regular`；盘前、盘后和休市时报价都是最近一次常规时段价格，标 `closed`（“已收盘”），`delayed: false`。`pollHintSec` 常规时段 15、盘前盘后 60、休市 300。
- **三方比对**：常规时段内每 5 分钟用 QQQ 和 TSLA 取一次三个源的报价（腾讯、东财各一次批量请求）和 Yahoo 当天 1 分钟线。每个源的落后秒数 = max(价格对齐估计, 成交时间戳滞后)；东财的 `f124` 是服务器时间，只用价格对齐。价格对齐只在“落后 ≥2 分钟”的匹配明显好于“0–1 分钟”时才算数（0–1 分钟误差 ≥5 个基点、最优误差不到它的三分之一且 ≤4 个基点），避免横盘时误判。最近 20 分钟两只参考标的波动都不到 8 个基点时，价格对齐下不了结论：东财这一轮记为“行情太平无法判断”，不改连续计数（这种时候落后几分钟的价格和现价几乎一样，影响也小）。
- 某个源**连续 3 次**（只算能判断的轮次）落后另外两家超过 60 秒 → 标记“延迟”，挪到路由最后；它给出的报价 `delayed: true`、`delaySec` 为估计的落后秒数；`health.check` 变为 `degraded` 并写明原因。连续 3 次正常后恢复。
- 熔断：403 / 429 立即熔断；其余连续失败 3 次熔断 2 分钟（目录 10 分钟）；东财 `push2his` 失败一次就熔断 10 分钟。熔断期间不发请求，直接走备用源。

## 日 K 与分钟 K

- 日 K：Yahoo（开高低收与量已按拆股调整：不复权时按“该日之后的拆股”乘回去；前复权用 `adjclose / close` 缩放）→ 腾讯 K 线（不复权原始价，顺序是开、收、高、低、量）→ 东财 `push2his`（不复权，熔断）。前复权只有 Yahoo 能提供。日期一律是**美东当地日期**。
- 收盘后 Yahoo 会在 16:00（提前收盘日 13:00）另给一根成交量为 0、价格为官方收盘价的“收盘竞价”K 线，插件把它并进当天前一根：1 分钟线常规时段 390 根，最后一根收盘价等于官方收盘价。盘中 Yahoo 在最后追加的“实时点”（时间戳不在整分钟上）会被去掉。
- 收盘后刚取到的当天日 K，成交量可能还不全（2026-12-17 收盘后 3 分钟实测：AAPL Yahoo 5470 万股、腾讯 6101 万股），收盘价已经是官方收盘价。所以宿主在美东 17:00 之后才把当天这根日 K 定稿入库，之前只在页面上用报价临时拼出今天这根。
- 分钟 K：Yahoo → 东财 `push2his`（北京时间、标的是结束时刻，插件换算成开始时刻）。Yahoo 的回看上限：1 分钟线最近 29 天、单次 7 天；5–30 分钟线最近 59 天；60 分钟线最近 729 天。超出部分截掉，保留最近的一段。

## 财报日、一致预期、资讯、季度财务（0.2）

插件进程默认只有 1 个，宿主一次只发一个请求。这四个方法一律**先答缓存**，单次调用不超过 3 秒，慢请求不会挡住报价。

| 方法 | 上游 | 缓存 | 没缓存时 |
|---|---|---|---|
| `events.upcoming`、`estimates.snapshot` | Yahoo `query2.finance.yahoo.com` 的 `quoteSummary`（`calendarEvents`、`earningsTrend`、`recommendationTrend`、`financialData` 一次取完，两个方法共用） | 12 小时（含“没有”） | 请求里**从不打上游**：排进后台队列，每 8 秒取一只，这次答 `pending` |
| `news.list` | 腾讯 `proxy.finance.qq.com` 个股资讯 | 10 分钟 | 后台现取，最多等 3 秒；等不到回 `-32003`，后台照常取完写缓存 |
| `financials.quarterly` | 东财 `datacenter.eastmoney.com` 美股 F10（`RPT_USF10_FN_GMAININDICATOR`） | 7 天（东财没有这只时 1 天） | 同上 |

缓存只在进程内存里，插件重启后重新取。每张缓存最多 500 只，满了只淘汰最久没更新的一只。

**后台协程不会带走进程。** 取 quoteSummary 的后台队列和资讯、季度财务的后台现取都在协程里解析上游返回；任何 panic 都在协程里接住：这只记成失败（原因“插件内部错误”，批量方法答 `failed`，单只方法回 -32003），写一行日志，进程和报价照常。

**同一只的几种写法。** 宿主在一次批量请求里给了同一只的几种写法（如 `aapl` 和 `AAPL`）时，每种写法都各回报一次，内容相同。

**-32003 一律快速返回。** 单只方法等不到上游（限速等令牌、上游慢）最多等 3 秒；上游熔断中、被拒时立即返回。后台请求照常取完写进缓存，下次调用直接有结果，宿主不必重试这一次。

**批量方法的四个列表。** `events.upcoming`、`estimates.snapshot` 请求里的每个代码恰好落在 `items`、`none`、`pending`、`failed` 之一：

- `none`：查过了，本来就没有。指数不发请求直接答 `none`；ETF 在 Yahoo 回 404 “No fundamentals data”；财报日已过、Yahoo 还没给下一次的，`events` 也答 `none`。
- `pending`：已排进后台队列（或缓存过期正在重取），宿主沿用上次的数据，过几分钟再调。
- `failed`：最近一次取失败（10 分钟内），或 Yahoo 这条线正在熔断。每条带白话原因（只到主机名，如“query2.finance.yahoo.com 熔断中，到 13:15 UTC；上次失败：Yahoo crumb 失效（重取后仍是 HTTP 401）”）和失败时间。失败超过 10 分钟、熔断结束后，下次调用重新排队。
- 缓存还没过期、最近一次重取失败超过 10 分钟的：先答缓存（`asOf` 是上次取到的时间），同时排队重取。

**Yahoo crumb。** 不带 crumb 的 `quoteSummary` 回 401。插件先请求 `fc.yahoo.com`（回 404，但会种 `.yahoo.com` 的 cookie），再取 `/v1/test/getcrumb`，带上 cookie 和 crumb 请求。cookie 和 crumb 只放内存、不写日志，只有这条线用带 cookie 的客户端；6 小时换一次。遇到 401 先重取一次 crumb 再试，仍是 401 就熔断 10 分钟；403、429 立即熔断 10 分钟。UA 沿用插件现有的（实测换 UA 会 429）。熔断期间 `health.check` 为 `degraded`，`message` 写明哪个主机、到什么时候、影响哪一块。报价用的 `query1` chart 接口单独限速、单独熔断，不受影响。

**字段口径（2026-12-21 实测）：**

- 财报日：`calendarEvents.earnings.earningsDate`（Unix 秒数组），换成美东日期。**“预估”看 `isEarningsDateEstimate`**；数组有两个元素时是预估区间，第二个是 `dateEnd`，也算预估。`estimated`：Yahoo 给了标记就照写 `true` / `false`，给的是区间一律 `true`；Yahoo 没给标记时写 `null`（协议里表示“不知道”，宿主按“日期待确认”处理，不当作已确认）。AAPL 下次财报 2027-01-28（预估）。
- 盘前 / 盘后是**从 Yahoo 给的时刻推断的**：美东 09:30 前为 `bmo`、16:00 及以后为 `amc`；00:00 整、盘中时刻、区间都写空串（不知道）。Yahoo 在公司确认前给的时刻本身也是估计（AAPL 给 16:00，实际常在 16:30），宿主要和“预估”一起看。
- 一致预期：`earningsTrend` 里 `0q`（本财季）的 EPS 与营收均值，`period` 是它的 `endDate`（Yahoo 按日历季度写，如 AAPL 2026-12-31，和公司财季结束日 12-27 可能差几天）。没有 `0q` 时退回 `calendarEvents` 的下次财报预期，`period` 为空。缺失的数值 Yahoo 写成 `{}`，插件交回 null，不当 0。
- 币种：EPS 与营收预期按财报币种 `financialData.financialCurrency`（**BABA 是 CNY**）；目标价是交易币种，`targetCurrency` 固定 USD。
- 评级分布：`recommendationTrend` 里 `0m`（当月）的家数；全是 0 时不给。

**腾讯资讯。** 接口要带交易所后缀（`usAAPL.OQ`、`usBABA.N`、`usACU.AM`，交易所不知道时先用一次腾讯批量报价学到）。腾讯是按**名称关键词**匹配的，不是按代码：大票夹着顺带提到的文章（“爱施德：拟向苹果公司申请赊销额度”），冷门股会串到同名公司（ACU 返回的多是印度 ACME Solar）。插件不做相关性过滤，原样交回；腾讯自己标的标题提及（`title_mention`，如 `sz002416,usAAPL`）转成标准代码放进 `mentions`（`002416.SZ`、`AAPL`、`09988.HK`；板块、指数等其余写法丢掉，最多 20 个），宿主过滤时优先用它。`time` 是北京时间，换成 Unix 毫秒；标题去掉控制字符和零宽字符、截到 200 字；链接只交回 http / https 的；`query.nameCn` 是插件当时知道的中文名（可能为空）。

**东财 F10。** 按 `SECURITY_CODE` 过滤，一次取 40 行。类股的写法没有找到：`BRK_B`、`BRK.B`、`BRK-B` 实测都回 9201（返回数据为空），插件按点号换下划线去查，查不到就答空列表，宿主不出现这一块。同一报告期有“单季报”“年报”“累计季报”等多行，**只交回单季（`Q`）和全年（`FY`）**，其余口径分不清的不返回（AAPL 2026-09-26：单季营收 1144.77 亿美元、全年 4788.34 亿美元）。按报告期从新到旧，同一天单季在前，总行数不超过 `limit`（缺省 8，最多 12）。币种跟着数据走（BABA 是 CNY）。同比、ROE、毛利率是**百分数**；单季行的 ROE 是单季的，**不年化**。`null`、`-` 交回 null。ETF、指数东财回 `9201 返回数据为空`，答空列表。

## 请求纪律

每个上游独立令牌桶：Yahoo、腾讯报价每分钟 9 次，东财 `push2delay` 8 次，腾讯 K 线和搜索 6 次，目录 4 次，`push2his` 2 次；0.2 新增的 Yahoo `quoteSummary` 8 次（后台队列实际每 8 秒一只）、`fc.yahoo.com` 4 次、腾讯资讯 6 次、东财 F10 6 次，各自独立熔断 10 分钟；资讯不知道交易所后缀时问腾讯报价，走单独的桶（每分钟 4 次），不占报价的令牌。报价类请求等令牌最多 3 秒，等不到就走备用源；K 线、清单最多等 25 秒（宿主单次调用 60 秒超时）。请求头只有通用浏览器 UA 和对应站点的 Referer，不带任何个人信息。

插件不落库、不写文件：目录、名称、搜索结果，以及 0.2 的财报日、一致预期、资讯、季度财务，都只缓存在进程内存里。

## 设置

| 键 | 说明 |
|---|---|
| `provider` | 预留给自填 Key 的付费实时源。目前（0.2.0）没有接入任何付费源，填了也只会在 `health.check` 里提示“还没有接入”，仍用免费源 |
| `api_key` | 与 `provider` 配套的密钥（`secret`），目前不使用、不打印 |

## 手工联调

以下环境变量只用于在测试机上手工验证降级逻辑。宿主只把清单 `env` 里声明过的变量传给插件，本插件没有声明它们，所以在主程序里运行时不会生效。

| 变量 | 作用 |
|---|---|
| `US_MARKET_TEST_LAG=tencent:600` | 该源返回 600 秒前抓到的报价（价格和时间戳都旧），用来验证“变慢 → 标记延迟 → 降级” |
| `US_MARKET_TEST_BLOCK=tencent,eastmoney` | 这些源的请求按 HTTP 403 处理（不真的发请求），用来验证“被封 → 切到备用源” |
| `US_MARKET_CHECK_SEC=60` | 三方比对间隔（秒，最少 30，默认 300） |

源名：`yahoo`、`tencent`、`eastmoney`。

## 已知限制

- 免费源拿不到退市股，任何全市场统计都有幸存者偏差（所以不做选股、云图）。
- 临时休市（国丧日、极端天气）只能事后补进 `calendar.go` 的 `specialClosures`。
- 东财 `push2his` 在部分出口 IP 上整天连不上，只作补缺。
- 只覆盖常规时段价格，不提供盘前盘后成交价。
