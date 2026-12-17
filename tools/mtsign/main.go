// mtsign 是与 minisign 兼容的 Ed25519 签名工具（只用于插件源索引）。
//
//	mtsign sign   -key-env MT_PLUGIN_MINISIGN_KEY -password-env MT_PLUGIN_MINISIGN_PASSWORD -t "可信注释" registry.json
//	mtsign verify -pubkey minisign.pub registry.json
//	mtsign keygen -secret-out minisign.key -pubkey-out minisign.pub [-password-env NAME]
//
// sign 只从环境变量读私钥与口令（不读文件、不打印），输出 <文件>.minisig（BLAKE2b 预哈希的 ED 格式，
// minisign 0.x/2.x 用 -V -P/-p 都能验）。keygen 主要用于 CI 演练；主人生成正式密钥请用 minisign -G -E。
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/mistquay/market-thermometer-plugins/internal/minisign"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	var err error
	switch os.Args[1] {
	case "sign":
		err = sign(os.Args[2:])
	case "verify":
		err = verify(os.Args[2:])
	case "keygen":
		err = keygen(os.Args[2:])
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "mtsign:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "用法：mtsign sign|verify|keygen [参数] 文件（-h 查看各子命令参数）")
	os.Exit(2)
}

func sign(args []string) error {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	keyEnv := fs.String("key-env", "MT_PLUGIN_MINISIGN_KEY", "存放私钥文件内容的环境变量")
	pwEnv := fs.String("password-env", "MT_PLUGIN_MINISIGN_PASSWORD", "存放私钥口令的环境变量（私钥未加密时可为空）")
	trusted := fs.String("t", "", "可信注释（会被签名）")
	out := fs.String("o", "", "签名文件路径，缺省为 <文件>.minisig")
	pubFile := fs.String("pubkey", "", "可选：签完后用这个公钥文件自检")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("sign 需要且只需要一个文件")
	}
	file := fs.Arg(0)
	keyText := os.Getenv(*keyEnv)
	if strings.TrimSpace(keyText) == "" {
		return fmt.Errorf("环境变量 %s 为空", *keyEnv)
	}
	password := []byte(strings.TrimRight(os.Getenv(*pwEnv), "\r\n"))
	sk, err := minisign.ParseSecretKey(keyText, password)
	clear(password)
	if err != nil {
		return err
	}
	msg, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	sig, err := minisign.Sign(sk, msg, "signature from minisign secret key", *trusted)
	if err != nil {
		return err
	}
	pub := sk.Public()
	clear(sk.Key)
	if _, err := minisign.Verify(pub, msg, sig); err != nil {
		return fmt.Errorf("签名自检失败：%w", err)
	}
	if *pubFile != "" {
		b, err := os.ReadFile(*pubFile)
		if err != nil {
			return err
		}
		want, err := minisign.ParsePublicKey(string(b))
		if err != nil {
			return err
		}
		if want.String() != pub.String() {
			return fmt.Errorf("私钥（ID %s）与公钥文件 %s（ID %s）不是一对：换钥后要同时更新公钥文件", minisign.KeyIDString(pub.KeyID), *pubFile, minisign.KeyIDString(want.KeyID))
		}
	}
	if *out == "" {
		*out = file + ".minisig"
	}
	if err := os.WriteFile(*out, []byte(sig), 0o644); err != nil {
		return err
	}
	fmt.Printf("已签名 %s → %s（密钥 ID %s）\n", file, *out, minisign.KeyIDString(pub.KeyID))
	return nil
}

func verify(args []string) error {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	pubFile := fs.String("pubkey", "minisign.pub", "公钥文件")
	pubText := fs.String("P", "", "公钥 base64（优先于 -pubkey）")
	sigFile := fs.String("x", "", "签名文件，缺省为 <文件>.minisig")
	_ = fs.Parse(args)
	if fs.NArg() != 1 {
		return fmt.Errorf("verify 需要且只需要一个文件")
	}
	file := fs.Arg(0)
	text := *pubText
	if text == "" {
		b, err := os.ReadFile(*pubFile)
		if err != nil {
			return err
		}
		text = string(b)
	}
	pk, err := minisign.ParsePublicKey(text)
	if err != nil {
		return err
	}
	if *sigFile == "" {
		*sigFile = file + ".minisig"
	}
	msg, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(*sigFile)
	if err != nil {
		return err
	}
	tc, err := minisign.Verify(pk, msg, string(sig))
	if err != nil {
		return err
	}
	fmt.Printf("签名有效（密钥 ID %s）\n可信注释：%s\n", minisign.KeyIDString(pk.KeyID), tc)
	return nil
}

func keygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	secOut := fs.String("secret-out", "minisign.key", "私钥输出文件（不会覆盖已有文件）")
	pubOut := fs.String("pubkey-out", "minisign.pub", "公钥输出文件（不会覆盖已有文件）")
	pwEnv := fs.String("password-env", "", "从该环境变量读取口令；为空则生成未加密私钥（等同 minisign -W）")
	_ = fs.Parse(args)
	var password []byte
	if *pwEnv != "" {
		password = []byte(strings.TrimRight(os.Getenv(*pwEnv), "\r\n"))
		if len(password) == 0 {
			return fmt.Errorf("环境变量 %s 为空", *pwEnv)
		}
	}
	sec, pub, err := minisign.GenerateKey(nil, password, 0, 0)
	clear(password)
	if err != nil {
		return err
	}
	for _, f := range []struct{ path, content string }{{*secOut, sec}, {*pubOut, pub.FileContent()}} {
		fh, err := os.OpenFile(f.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		_, werr := fh.WriteString(f.content)
		cerr := fh.Close()
		if werr != nil || cerr != nil {
			return fmt.Errorf("写入 %s 失败", f.path)
		}
	}
	fmt.Printf("已生成密钥对（ID %s）：私钥 %s，公钥 %s\n", minisign.KeyIDString(pub.KeyID), *secOut, *pubOut)
	return nil
}
