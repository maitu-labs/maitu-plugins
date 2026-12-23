# market-thermometer-plugins

[market-thermometer（脉图投研）](https://github.com/maitu-labs/maitu) 的官方插件仓库：Go SDK、官方插件、CI，以及签名发布的官方插件源。

- 官方插件源：`https://maitu-labs.github.io/maitu-plugins/registry.json`
- 签名：`https://maitu-labs.github.io/maitu-plugins/registry.json.minisig`（minisign，Ed25519）
- 安装包：GitHub Release 资产（tag `<插件名>/vX.Y.Z`）
- 协议正文：主仓库 [`docs/plugin-protocol.md`](https://github.com/maitu-labs/maitu/blob/main/docs/plugin-protocol.md)（方法与字段以 Schema 为准）；主人怎么安装、升级、回滚、排障：主仓库 [`docs/deploy.md` 第 9 节](https://github.com/maitu-labs/maitu/blob/main/docs/deploy.md#9-插件)。插件在主程序“系统 → 插件”页安装，默认什么都不装，没装时相关入口一个都不出现。

## 目录

```
sdk/go/mtplugin/     Go SDK（零第三方依赖）：JSON-RPC 循环、协议协商、标准错误码、health 统计、令牌桶限速、内嵌时区库
sdk/schema/          协议 v2 的 JSON Schema（与主仓库 docs/plugin-protocol/schema/ 逐字节一致，CI 比对哈希）
                     + registry.schema.json（插件源索引 schema 2）
plugins/hello/       最小示例插件（假数据，协议 v1 兼容），用于全链路联调
plugins/us-market/   美股行情（market_source，协议 v2）：免费源主备路由 + 三方比对，见 plugins/us-market/README.md
plugins/ths-finance/ 同花顺金融数据插件（协议 v2：专题数据集 + 日线 Parquet 缓存，需主人自填 Key）
plugins/_template/   新插件模板
tools/pluginpack/    构建并打包插件（CGO_ENABLED=0 -trimpath 静态编译，检查静态 ELF）
tools/smoke/         冒烟：按宿主的方式启动插件，走 initialize / health.check / shutdown，并用 Schema 校验回包
tools/registry-gen/  从 GitHub Release 生成 registry.json
tools/mtsign/        与 minisign 兼容的签名 / 验签工具（私钥只从环境变量读进内存）
internal/            minisign 格式实现、索引生成逻辑
minisign.pub         官方插件源公钥（见下文“签名密钥与仓库配置”）
```

## 规矩

- 官方插件只收 **Go 静态二进制**：一律 `CGO_ENABLED=0` 编译。官方镜像是 distroless（没有 shell、没有 libc、没有 Python），Python 插件只能本机开发用，不进官方源。
- 插件**不得**打开主程序的 `mt.db`、`market.duckdb`、`tick.duckdb`，只能通过协议返回数据；自己的缓存只能写 `data/plugin-cache/<插件ID>/`。
- 标准输出只写协议响应，日志写标准错误。SDK 会把 `os.Stdout` 指到标准错误，误用 `fmt.Println` 也不会破坏协议。
- 对外请求要克制：每个上游每分钟个位数请求，用 `mtplugin.NewLimiter` 限速、`Health.Transport` 记统计，被限流或连续失败时 `Health.Cooldown` 熔断。请求头不带任何个人信息。
- 密钥类配置（`secret: true`）由主人在主程序设置里填写，插件不要打印。**CI 不需要也不允许配置任何数据源的 Key**，测试一律用录制好的假响应。

## 写一个插件

1. 复制 `plugins/_template` 为 `plugins/<插件名>`，改 `plugin.json`：
   - `name` 与目录名一致（小写字母、数字、`-`、`_`，最长 40）；`runtime` 固定 `binary`，不写 `entry`（二进制固定叫 `plugin` / `plugin.exe`）。
   - 协议 v2 的类型（`market_source`、`dataset_source`）或用到 `provides`、`markets` 时，写 `"protocolVersion": 2`；需要新版主程序时写 `minHostVersion`。
   - 字段以 `sdk/schema/manifest.schema.json` 为准，CI 会校验。
2. 用 SDK 实现方法，名称、版本、能力从内嵌的 `plugin.json` 读取：

   ```go
   //go:embed plugin.json
   var manifest []byte

   func main() {
       p, _, err := mtplugin.FromManifest(manifest)
       if err != nil { log.Fatal(err) }
       p.OnInit = func(ctx context.Context, in mtplugin.Init) error { /* 读 in.Config */ return nil }
       mtplugin.Handle(p, "quotes.snapshot", func(ctx context.Context, req QuoteReq) (QuoteResp, error) {
           if key == "" { return QuoteResp{}, mtplugin.NotConfigured("填写 API Key 后启用") }
           ...
       })
       if err := p.Serve(); err != nil { log.Fatal(err) }
   }
   ```

   - 错误码：`NotConfigured`（-32001）、`Unauthorized`（-32002，带能力名）、`UpstreamUnavailable`（-32003）、`RateLimited`（-32029，带建议冷却秒数）；方法不存在由 SDK 自动回 -32601。
   - `health.check` 由 SDK 内置：汇总 `p.Health` 的上游统计，`p.Status` 可自报 `not_configured` 等状态。宿主每 60 秒调用一次，不要在里面发外部请求。
   - 协议 v1 的宿主发 `initialize {protocol: 1}` 时 SDK 只回 `{}`；协议 v2 时回 `{protocolVersion, capabilities, markets}`。
3. 写 `main_test.go`：用 `ServeIO` 喂请求，用 `sdk/schema` 校验回包（参考 `plugins/hello/main_test.go`）。
4. 本地自查（只做编译检查，测试交给 CI）：

   ```sh
   gofmt -l . && go build ./... && go vet ./... ./plugins/_template
   go run ./tools/pluginpack -plugin <插件名> -targets linux/amd64 -out dist   # 可选：打包
   ```

## CI 与发布

| 工作流 | 触发 | 做什么 |
|---|---|---|
| `ci.yml` | PR、推 main | gofmt、vet、`go test`（含协议契约测试）；`sdk/schema/` 与主仓库 `docs/plugin-protocol/schema/` 的每个 `.json` 逐个比对哈希（改协议时先合主仓库，再把文件原样拷过来）；用临时密钥演练“打包 → 生成索引 → 签名 → minisign 命令行验签”（有口令、无口令两条路径）；按改动路径选插件，在 `linux/amd64`、`linux/arm64`（`ubuntu-24.04-arm` 原生）、`windows/amd64`、`darwin/arm64` 原生 runner 上打包并冒烟；gitleaks 扫全部历史和工作树，出现疑似密钥（含 minisign 私钥）就失败，测试夹具的例外按“规则 + 文件 + 值”写在 `.gitleaks.toml` |
| `release.yml` | 推 tag `<插件名>/vX.Y.Z` | 测试 → 构建 4 个平台 zip（二进制 + plugin.json + LICENSE + README）→ 冒烟 → 上传到同名 GitHub Release（附 SHA256SUMS）。tag 与 `plugin.json` 的版本不一致、或该 Release 已存在时失败 |
| `pages.yml` | `release` 成功完成后自动；也可手动运行 | `registry-gen` 扫描所有 Release 生成 `registry.json`（每个插件保留最近 5 个版本，`serial` = 线上 serial + 1）→ 用 Secret 里的私钥签名 → 用 minisign 命令行独立验签 → 部署到 GitHub Pages |

### 发一个新版本

```sh
# 1. 在 PR 里改 plugins/<插件名>/plugin.json 的 version（例如 0.1.1），合入 main
# 2. 在 main 的最新提交上打 tag 并推送
git checkout main && git pull
git tag hello/v0.1.1
git push origin hello/v0.1.1
```

几分钟后 Release 出现 4 个平台的 zip，`registry.json` 自动更新并重新签名。已发布的版本号不能复用：要修复就发新的补丁版本。

### 回滚某个插件

- **主人在主程序里回滚**（推荐）：索引里每个插件保留最近 5 个版本，在主程序“系统 → 插件”页对该插件选“回滚到 vx.y.z”或“安装指定版本”（都要再输一次管理员口令）。这一步不需要动本仓库。
- **把有问题的版本从官方源下架**：在 GitHub 上把该 Release 改成 *Pre-release*（或删除），然后在 Actions 里手动运行 `pages` 工作流。索引重新生成后不再包含这个版本，`serial` 照常加 1，最新版本自动退回上一个正式版本。不要删除或移动已推送的 tag 去“覆盖”旧版本。
- 插件不碰主程序的数据库，回滚只换插件版本，不动数据。

### 校验官方源

```sh
curl -fsSLO https://maitu-labs.github.io/maitu-plugins/registry.json
curl -fsSLO https://maitu-labs.github.io/maitu-plugins/registry.json.minisig
minisign -V -p minisign.pub -m registry.json        # 或：go run ./tools/mtsign verify -pubkey minisign.pub registry.json
```

签名的可信注释形如 `schema:2 id:official serial:12 updatedAt:2026-12-20T08:00:00Z file:registry.json`。

`registry.json` 是 schema 2（见 `sdk/schema/registry.schema.json`）：每个插件有 `versions`（从新到旧，最多 5 个，每个版本带 `protocolVersion`、`minHostVersion`、`releasedAt` 和 4 个平台的 `url` + `sha256`）；同时平铺最新版本的 `version` 与 `downloads`，只认 schema 1 的老主程序也能安装最新版。

## 签名密钥与仓库配置

### 当前公钥

```
untrusted comment: minisign public key FE15898B30F1F254
RWRU8vEwi4kV/nv3KHPgycCFhKl6B5JT13C7SW2zj2IdZKX7KLTKm6/6
```

这是官方插件源正在使用的签名公钥，主程序里内置的也是这一把。

- 私钥只存在本仓库的 Actions Secret 里，**没有备份**，也取不出来。不要删除或覆盖这两个 Secret，不要删除本仓库或用“新建仓库再推代码”代替转移。
- 签名只能证明索引来自本仓库、没有被改过。信不信任这个来源、装不装插件，由用户自己决定。

### 仓库需要的配置

| 配置 | 位置 | 值 |
|---|---|---|
| `MT_PLUGIN_MINISIGN_KEY` | Settings → Secrets and variables → Actions | minisign 私钥文件的全部内容 |
| `MT_PLUGIN_MINISIGN_PASSWORD` | 同上 | 生成私钥时设的口令（没设口令就不用配） |
| Pages | Settings → Pages → Source | GitHub Actions |
| Workflow permissions | Settings → Actions → General | Read and write permissions |

主仓库不需要和签名有关的 Secret：公钥不是机密，直接写进主程序代码。

### 私钥丢失或泄露时怎么换

平时用不到。补救办法是重新生成一对密钥，并让主程序在一段时间里同时认新旧两把公钥。已装的插件全程不受影响，只是补好之前发不了新索引、查不了更新。

**先确认真的丢了**（覆盖 Secret 不可逆）。重跑一次 CI 里的“正式签名密钥自检”，看日志：

| 日志 | 说明 |
|---|---|
| `仓库没有配置 MT_PLUGIN_MINISIGN_KEY` | 私钥的 Secret 不在了 |
| `私钥口令错误或私钥已损坏` | 口令的 Secret 不在了，或值不对。口令同样没有备份，按丢失处理 |
| `不是一对` | 私钥还在，但 `minisign.pub` 被改了。改回来就行，不是丢失 |
| 装工具、下载依赖之类的报错 | 和密钥无关，重跑 |

**顺序不能乱：主程序先部署，再发布新密钥签的索引。** 顺序反了，已部署的主程序会拒绝新索引。

1. **生成新密钥，直接写进 Secret**，私钥和口令不打印、不留文件、不贴进聊天、Issue 或提交：

   ```sh
   k=$(mktemp -d); export NEWPW=$(openssl rand -hex 24)
   go run ./tools/mtsign keygen -secret-out "$k/key" -pubkey-out "$k/pub" -password-env NEWPW
   gh secret set MT_PLUGIN_MINISIGN_KEY -R maitu-labs/maitu-plugins < "$k/key"
   printf %s "$NEWPW" | gh secret set MT_PLUGIN_MINISIGN_PASSWORD -R maitu-labs/maitu-plugins
   cat "$k/pub"          # 只有公钥可以显示，记下来
   rm -rf "$k"; unset NEWPW
   ```

   改用 minisign 命令行生成时**必须加 `-E`**（`minisign -G -E`）：minisign 2.0 起默认生成 SLH-DSA（后量子）密钥，主程序验不了。公钥第二行应以 `RW` 开头。
2. **主仓库 PR**：把新公钥加进 `internal/plugin/market/trust.go`，和原来那把并列（主程序最多同时内置 2 把）。单测要断言正好解析出 2 把，并核对两个密钥 ID：解析不了的公钥会被悄悄跳过，只看编译通过不够。合并后确认主程序新版本已经部署。
3. **本仓库 PR**：把根目录 `minisign.pub` 和本 README 的“当前公钥”换成新的。PR 上的“正式签名密钥自检”变绿，就证明新私钥、口令和公钥是一对，再合并。
4. 在 Actions 里手动运行一次 `pages`，用新密钥重新签名索引。`serial` 照常加 1，不会重来。然后在主程序“系统 → 插件”点“检查更新”。
5. 新旧主程序都正常后，再在主仓库开 PR 去掉旧公钥。

## 许可

MIT，见 [LICENSE](LICENSE)。
