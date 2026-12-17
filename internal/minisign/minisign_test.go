package minisign

import (
	"bytes"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// 低成本 KDF 参数（N=2^10），只用于测试里自己生成的密钥。
const testOps, testMem = 32768, 1 << 20

func TestVerifyMinisignSamples(t *testing.T) {
	msg := []byte(read(t, "msg.txt"))
	enc, err := ParsePublicKey(read(t, "enc.pub"))
	if err != nil {
		t.Fatal(err)
	}
	if KeyIDString(enc.KeyID) != "E9204C9C49539677" {
		t.Fatalf("密钥 ID 解析错误：%s", KeyIDString(enc.KeyID))
	}
	plain, err := ParsePublicKey(read(t, "plain.pub"))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		pk      PublicKey
		sig     string
		comment string
	}{
		{enc, "msg.txt.minisig", "trusted fixture comment"},
		{enc, "msg.txt.legacy.minisig", "legacy fixture"},
		{plain, "msg.txt.plain.minisig", "nopw"},
	}
	for _, c := range cases {
		tc, err := Verify(c.pk, msg, read(t, c.sig))
		if err != nil {
			t.Fatalf("%s：%v", c.sig, err)
		}
		if tc != c.comment {
			t.Fatalf("%s 可信注释 %q", c.sig, tc)
		}
	}
	// 文件被改、换公钥、可信注释被改都必须失败。
	if _, err := Verify(enc, append(bytes.Clone(msg), 'x'), read(t, "msg.txt.minisig")); err == nil {
		t.Fatal("文件被改应校验失败")
	}
	if _, err := Verify(plain, msg, read(t, "msg.txt.minisig")); err == nil {
		t.Fatal("公钥不符应校验失败")
	}
	tampered := strings.Replace(read(t, "msg.txt.minisig"), "trusted fixture comment", "trusted fixture c0mment", 1)
	if _, err := Verify(enc, msg, tampered); err == nil {
		t.Fatal("可信注释被改应校验失败")
	}
	// 公钥文件可以只给 base64 那一行；CRLF 也能解析。
	line := strings.Split(read(t, "enc.pub"), "\n")[1]
	if pk, err := ParsePublicKey(line); err != nil || pk.String() != enc.String() {
		t.Fatalf("单行公钥解析失败：%v", err)
	}
	crlf := strings.ReplaceAll(read(t, "msg.txt.minisig"), "\n", "\r\n")
	if _, err := Verify(enc, msg, crlf); err != nil {
		t.Fatalf("CRLF 签名文件应能解析：%v", err)
	}
}

func TestParseMinisignSecretKeys(t *testing.T) {
	msg := []byte(read(t, "msg.txt"))
	// minisign 生成的加密私钥（scrypt N=2^20，约 1GiB 内存、数秒）。
	sk, err := ParseSecretKey(read(t, "enc.key"), []byte("fixturepw"))
	if err != nil {
		t.Fatal(err)
	}
	pub, _ := ParsePublicKey(read(t, "enc.pub"))
	if sk.Public().String() != pub.String() {
		t.Fatal("解密出的私钥与公钥不是一对")
	}
	sig, err := Sign(sk, msg, "", "signed by go")
	if err != nil {
		t.Fatal(err)
	}
	if tc, err := Verify(pub, msg, sig); err != nil || tc != "signed by go" {
		t.Fatalf("Go 签名应能被验证：%v %q", err, tc)
	}
	if !strings.HasPrefix(strings.Split(sig, "\n")[1], "RUR") { // base64("ED"...) 以 RUR 开头
		t.Fatalf("应输出 ED 预哈希格式：%s", sig)
	}

	plain, err := ParseSecretKey(read(t, "plain.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	plainPub, _ := ParsePublicKey(read(t, "plain.pub"))
	if plain.Public().String() != plainPub.String() {
		t.Fatal("未加密私钥解析错误")
	}
	if _, err := ParseSecretKey(read(t, "enc.key"), nil); err == nil {
		t.Fatal("加密私钥没有口令应报错")
	}
}

func TestWrongPassword(t *testing.T) {
	key, _, err := GenerateKey(rand.Reader, []byte("right"), testOps, testMem)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSecretKey(key, []byte("wrong")); err != ErrPassword {
		t.Fatalf("口令错误应返回 ErrPassword：%v", err)
	}
}

func TestGenerateSignVerifyRoundTrip(t *testing.T) {
	for _, pw := range [][]byte{nil, []byte("pw")} {
		key, pub, err := GenerateKey(rand.Reader, pw, testOps, testMem)
		if err != nil {
			t.Fatal(err)
		}
		sk, err := ParseSecretKey(key, pw)
		if err != nil {
			t.Fatal(err)
		}
		pub2, err := ParsePublicKey(pub.FileContent())
		if err != nil || pub2.String() != pub.String() {
			t.Fatalf("公钥文件往返失败：%v", err)
		}
		msg := []byte(`{"schema":2,"serial":1}` + "\n")
		sig, err := Sign(sk, msg, "", "serial:1")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Verify(pub2, msg, sig); err != nil {
			t.Fatal(err)
		}
		parsed, err := ParseSignature(sig)
		if err != nil || parsed.String() != sig {
			t.Fatalf("签名文件往返失败：%v", err)
		}
	}
}

func TestRejectsBadInput(t *testing.T) {
	sk, err := ParseSecretKey(read(t, "plain.key"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Sign(sk, []byte("x"), "", "line1\nline2"); err == nil {
		t.Fatal("可信注释含换行应拒绝")
	}
	if _, err := ParsePublicKey("untrusted comment: x\nnot-base64"); err == nil {
		t.Fatal("非法公钥应报错")
	}
	// minisign 2.x 的 SLH-DSA 公钥（前两字节不是 Ed）要给出白话提示。
	if _, err := ParsePublicKey("U0ydTozIP3s57PgrY/1q9ZDA1h28+6Yg2Omth5KCXI18cSA/YcLZe3ks"); err == nil {
		t.Fatal("非 Ed25519 公钥应拒绝")
	}
	if _, err := ParseSignature("only\nthree\nlines\n"); err == nil {
		t.Fatal("行数不对应报错")
	}
}

func TestPickParams(t *testing.T) {
	// minisign 默认参数（libsodium SENSITIVE）对应 N=2^20, r=8, p=1。
	n, r, p := pickParams(DefaultOpsLimit, DefaultMemLimit)
	if n != 20 || r != 8 || p != 1 {
		t.Fatalf("SENSITIVE 参数换算错误：N=2^%d r=%d p=%d", n, r, p)
	}
	n, r, p = pickParams(testOps, testMem)
	if n != 10 || r != 8 || p != 1 {
		t.Fatalf("测试参数换算错误：N=2^%d r=%d p=%d", n, r, p)
	}
}
