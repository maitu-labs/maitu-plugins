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
- 分钟 K：Yahoo → 东财 `push2his`（北京时间、标的是结束时刻，插件换算成开始时刻）。Yahoo 的回看上限：1 分钟线最近 29 天、单次 7 天；5–30 分钟线最近 59 天；60 分钟线最近 729 天。超出部分截掉，保留最近的一段。

## 请求纪律

每个上游独立令牌桶：Yahoo、腾讯报价每分钟 9 次，东财 `push2delay` 8 次，腾讯 K 线和搜索 6 次，目录 4 次，`push2his` 2 次。报价类请求等令牌最多 3 秒，等不到就走备用源；K 线、清单最多等 25 秒（宿主单次调用 60 秒超时）。请求头只有通用浏览器 UA 和对应站点的 Referer，不带任何个人信息。

插件不落库、不写文件：目录、名称、搜索结果只缓存在进程内存里。

## 设置

| 键 | 说明 |
|---|---|
| `provider` | 预留给自填 Key 的付费实时源（方案 8.5）。0.1.0 没有接入任何付费源，填了也只会在 `health.check` 里提示“还没有接入”，仍用免费源 |
| `api_key` | 与 `provider` 配套的密钥（`secret`），0.1.0 不使用、不打印 |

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
