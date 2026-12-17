# 测试数据

- `api/*.json`：同花顺金融数据 API 官方文档里的响应示例，逐字摘自 [Hithink-Tech-Org/Financial-API](https://github.com/Hithink-Tech-Org/Financial-API)（MIT）的 `docs/api/` 目录，提交 `8ad42c817b384a2274c1b5b315c13468a8ab0ed2`：

  | 文件 | 文档页 | 小节 |
  |---|---|---|
  | `limit-up-pool.json` | `a-share/limit-up-data.md` | 涨停股票池 |
  | `limit-down-pool.json` | 同上 | 跌停股票池 |
  | `limit-break-pool.json` | 同上 | 炸板股票池 |
  | `limit-up-ladder.json` | 同上 | 连板天梯 |
  | `limit-up-statistics.json` | `a-share/special-data-limit-up-statistics.md` | 响应示例 |
  | `anomaly-analysis-list.json` | `a-share/anomaly-analysis.md` | 个股异动原因列表 |
  | `anomaly-analysis-stock.json` | 同上 | 按股票查询个股异动原因 |
  | `news-anomaly-analysis.json` | `news/anomaly-analysis.md` | 响应示例 |
  | `ths-index-list.json` | `index/a-share-index.md` | 同花顺指数列表 |
  | `ths-stock-list.json` | 同上 | 同花顺指数成分股 |
  | `income-statements-batch.json` | `a-share/financials.md` | 批量利润表 |
  | `balance-sheets-batch.json` | 同上 | 批量资产负债表 |
  | `cash-flow-statements-batch.json` | 同上 | 批量现金流量表 |
  | `financials-indicators.json` | `a-share/financials-indicators.md` | 响应示例 |

  `docs/api/market-dumps.md` 没有 JSON 示例，预签名接口的响应按文档的字段表（`data.presigned_url`、`data.presigned_url_expires_at`）在测试里构造；错误信封按 `docs/api/README.md` 的错误表构造（`data` 为 `null`）。
- `daily-k.parquet`、`daily-k-10d.parquet`、`adjustment-factors.parquet`：按 `market-dumps.md` 的列名生成的小样本，数据是编的。生成器见 `gen/main.go`，三个文件故意用了不同的物理类型。
