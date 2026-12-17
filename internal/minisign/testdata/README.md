# minisign 测试样本

全部由 minisign 2.0.1 命令行生成，**仅用于单元测试的一次性密钥**，与插件源的签名密钥无关：

- `enc.key` / `enc.pub`：`minisign -G -E`，口令 `fixturepw`（加密私钥，scrypt）。
- `plain.key` / `plain.pub`：`minisign -G -E -W`（未加密私钥）。
- `msg.txt.minisig`：`minisign -S -s enc.key -m msg.txt -t 'trusted fixture comment'`（默认 ED 预哈希格式）。
- `msg.txt.legacy.minisig`：同上加 `-l`（旧的 Ed 格式，不预哈希），可信注释 `legacy fixture`。
- `msg.txt.plain.minisig`：`minisign -S -s plain.key -m msg.txt -t 'nopw'`。
