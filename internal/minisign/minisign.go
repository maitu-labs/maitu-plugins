// Package minisign 实现与 minisign 命令行兼容的 Ed25519 密钥、签名与验签（不支持 2.x 的 SLH-DSA）。
//
// 格式（https://jedisct1.github.io/minisign/）：
//   - 公钥：base64("Ed" ‖ keyID[8] ‖ pk[32])，共 42 字节；
//   - 签名文件四行：untrusted comment、base64(alg[2] ‖ keyID[8] ‖ sig[64])、trusted comment、
//     base64(globalSig[64])。alg 为 "ED" 时 sig 签的是 BLAKE2b-512(文件)（minisign 默认），
//     为 "Ed" 时签的是文件原文（旧格式）；globalSig 签的是 sig ‖ trusted comment；
//   - 私钥：base64("Ed" ‖ kdfAlg[2] ‖ "B2" ‖ salt[32] ‖ opslimit[8] ‖ memlimit[8] ‖ enc(keyID[8] ‖ sk[64] ‖ chk[32]))，
//     kdfAlg 为 "Sc" 时用 scrypt(口令) 生成的密钥流异或加密，为 "\0\0" 时不加密（minisign -W）。
//
// 私钥只在内存中处理，本包不读写文件。
package minisign

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/scrypt"
)

const (
	untrustedPrefix = "untrusted comment: "
	trustedPrefix   = "trusted comment: "

	// minisign 生成加密私钥时使用的 libsodium SENSITIVE 参数（对应 scrypt N=2^20, r=8, p=1，约 1GiB 内存）。
	DefaultOpsLimit = 33554432
	DefaultMemLimit = 1073741824

	secretKeyLen = 2 + 2 + 2 + 32 + 8 + 8 + 104
)

var (
	algEd       = [2]byte{'E', 'd'} // 公钥与私钥的签名算法；签名中表示不预哈希的旧格式
	algPrehash  = [2]byte{'E', 'D'} // 签名：BLAKE2b-512 预哈希（minisign 默认）
	kdfScrypt   = [2]byte{'S', 'c'}
	kdfNone     = [2]byte{0, 0}
	chkBlake2b  = [2]byte{'B', '2'}
	ErrPassword = errors.New("私钥口令错误或私钥已损坏（校验和不符）")
)

// PublicKey 是 minisign Ed25519 公钥。
type PublicKey struct {
	KeyID [8]byte
	Key   ed25519.PublicKey
}

// SecretKey 是解密后的 minisign Ed25519 私钥。
type SecretKey struct {
	KeyID [8]byte
	Key   ed25519.PrivateKey
}

// KeyIDString 返回 minisign 显示的密钥 ID（小端序十六进制，大写）。
func KeyIDString(id [8]byte) string {
	b := id
	for i, j := 0, 7; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return strings.ToUpper(hex.EncodeToString(b[:]))
}

// Public 返回私钥对应的公钥。
func (s *SecretKey) Public() PublicKey {
	return PublicKey{KeyID: s.KeyID, Key: s.Key.Public().(ed25519.PublicKey)}
}

// ParsePublicKey 解析公钥：可以是公钥文件全文（两行），也可以只是 base64 那一行。
func ParsePublicKey(text string) (PublicKey, error) {
	var pk PublicKey
	line := ""
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, untrustedPrefix) || strings.HasPrefix(l, "untrusted comment:") {
			continue
		}
		line = l
		break
	}
	raw, err := base64.StdEncoding.DecodeString(line)
	if err != nil || len(raw) != 42 {
		return pk, errors.New("公钥格式错误：应为 base64 编码的 42 字节")
	}
	if [2]byte(raw[0:2]) != algEd {
		return pk, fmt.Errorf("不支持的公钥算法 %q（只支持 Ed25519；minisign 2.x 请用 -G -E 生成）", raw[0:2])
	}
	copy(pk.KeyID[:], raw[2:10])
	pk.Key = ed25519.PublicKey(bytes.Clone(raw[10:42]))
	return pk, nil
}

// String 返回公钥的 base64 行。
func (p PublicKey) String() string {
	raw := make([]byte, 0, 42)
	raw = append(raw, algEd[:]...)
	raw = append(raw, p.KeyID[:]...)
	raw = append(raw, p.Key...)
	return base64.StdEncoding.EncodeToString(raw)
}

// FileContent 返回与 minisign 相同格式的公钥文件内容。
func (p PublicKey) FileContent() string {
	return untrustedPrefix + "minisign public key " + KeyIDString(p.KeyID) + "\n" + p.String() + "\n"
}

// Signature 是解析后的签名文件。
type Signature struct {
	UntrustedComment string
	Algorithm        [2]byte
	KeyID            [8]byte
	Sig              [64]byte
	TrustedComment   string
	GlobalSig        [64]byte
}

// ParseSignature 解析 .minisig 文件内容。
func ParseSignature(text string) (Signature, error) {
	var s Signature
	if !utf8.ValidString(text) {
		return s, errors.New("签名文件不是合法 UTF-8")
	}
	lines := strings.Split(text, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], "\r") // 与 minisign 一样容忍 CRLF
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) != 4 {
		return s, fmt.Errorf("签名文件应为 4 行，实际 %d 行", len(lines))
	}
	if !strings.HasPrefix(lines[0], untrustedPrefix) {
		return s, errors.New("签名文件第 1 行应为 untrusted comment")
	}
	s.UntrustedComment = strings.TrimPrefix(lines[0], untrustedPrefix)
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[1]))
	if err != nil || len(raw) != 74 {
		return s, errors.New("签名格式错误：应为 base64 编码的 74 字节")
	}
	copy(s.Algorithm[:], raw[0:2])
	if s.Algorithm != algEd && s.Algorithm != algPrehash {
		return s, fmt.Errorf("不支持的签名算法 %q", raw[0:2])
	}
	copy(s.KeyID[:], raw[2:10])
	copy(s.Sig[:], raw[10:74])
	if !strings.HasPrefix(lines[2], trustedPrefix) {
		return s, errors.New("签名文件第 3 行应为 trusted comment")
	}
	s.TrustedComment = strings.TrimPrefix(lines[2], trustedPrefix)
	g, err := base64.StdEncoding.DecodeString(strings.TrimSpace(lines[3]))
	if err != nil || len(g) != 64 {
		return s, errors.New("全局签名格式错误：应为 base64 编码的 64 字节")
	}
	copy(s.GlobalSig[:], g)
	return s, nil
}

// String 返回签名文件内容（四行，结尾换行）。
func (s Signature) String() string {
	raw := make([]byte, 0, 74)
	raw = append(raw, s.Algorithm[:]...)
	raw = append(raw, s.KeyID[:]...)
	raw = append(raw, s.Sig[:]...)
	return untrustedPrefix + s.UntrustedComment + "\n" +
		base64.StdEncoding.EncodeToString(raw) + "\n" +
		trustedPrefix + s.TrustedComment + "\n" +
		base64.StdEncoding.EncodeToString(s.GlobalSig[:]) + "\n"
}

// Verify 校验 message 的签名，成功时返回可信注释。
func Verify(pk PublicKey, message []byte, sigText string) (string, error) {
	s, err := ParseSignature(sigText)
	if err != nil {
		return "", err
	}
	if s.KeyID != pk.KeyID {
		return "", fmt.Errorf("签名密钥 ID %s 与公钥 %s 不一致", KeyIDString(s.KeyID), KeyIDString(pk.KeyID))
	}
	signed := message
	if s.Algorithm == algPrehash {
		h := blake2b.Sum512(message)
		signed = h[:]
	}
	if !ed25519.Verify(pk.Key, signed, s.Sig[:]) {
		return "", errors.New("签名校验失败：文件被改动或签名不属于该公钥")
	}
	global := append(bytes.Clone(s.Sig[:]), s.TrustedComment...)
	if !ed25519.Verify(pk.Key, global, s.GlobalSig[:]) {
		return "", errors.New("可信注释校验失败：注释被改动")
	}
	return s.TrustedComment, nil
}

// Sign 用 BLAKE2b-512 预哈希（minisign 默认的 ED 格式）签名 message。
// trustedComment 不能含换行或控制字符。
func Sign(sk *SecretKey, message []byte, untrustedComment, trustedComment string) (string, error) {
	if err := checkComment(trustedComment); err != nil {
		return "", fmt.Errorf("可信注释：%w", err)
	}
	if err := checkComment(untrustedComment); err != nil {
		return "", fmt.Errorf("不可信注释：%w", err)
	}
	if untrustedComment == "" {
		untrustedComment = "signature from minisign secret key"
	}
	h := blake2b.Sum512(message)
	s := Signature{UntrustedComment: untrustedComment, Algorithm: algPrehash, KeyID: sk.KeyID, TrustedComment: trustedComment}
	copy(s.Sig[:], ed25519.Sign(sk.Key, h[:]))
	global := append(bytes.Clone(s.Sig[:]), trustedComment...)
	copy(s.GlobalSig[:], ed25519.Sign(sk.Key, global))
	return s.String(), nil
}

func checkComment(c string) error {
	if !utf8.ValidString(c) {
		return errors.New("不是合法 UTF-8")
	}
	for _, r := range c {
		if r < 0x20 || r == 0x7f {
			return errors.New("不能含换行或控制字符")
		}
	}
	return nil
}

// ParseSecretKey 解析私钥文件内容（或只有 base64 那一行）。加密私钥需要口令，未加密私钥忽略口令。
func ParseSecretKey(text string, password []byte) (*SecretKey, error) {
	line := ""
	for _, l := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "untrusted comment:") {
			continue
		}
		line = l
		break
	}
	raw, err := base64.StdEncoding.DecodeString(line)
	if err != nil || len(raw) != secretKeyLen {
		return nil, fmt.Errorf("私钥格式错误：应为 base64 编码的 %d 字节", secretKeyLen)
	}
	if [2]byte(raw[0:2]) != algEd {
		return nil, fmt.Errorf("不支持的私钥算法 %q（只支持 Ed25519；minisign 2.x 请用 -G -E 生成）", raw[0:2])
	}
	if [2]byte(raw[4:6]) != chkBlake2b {
		return nil, fmt.Errorf("不支持的私钥校验算法 %q", raw[4:6])
	}
	salt := raw[6:38]
	ops := binary.LittleEndian.Uint64(raw[38:46])
	mem := binary.LittleEndian.Uint64(raw[46:54])
	keynum := bytes.Clone(raw[54:])
	switch [2]byte(raw[2:4]) {
	case kdfScrypt:
		if len(password) == 0 {
			return nil, errors.New("私钥已加密，需要口令")
		}
		stream, err := deriveStream(password, salt, ops, mem)
		if err != nil {
			return nil, err
		}
		subtle.XORBytes(keynum, keynum, stream)
		clear(stream)
	case kdfNone:
	default:
		return nil, fmt.Errorf("不支持的私钥加密算法 %q", raw[2:4])
	}
	defer clear(keynum)
	sk := &SecretKey{Key: ed25519.PrivateKey(bytes.Clone(keynum[8:72]))}
	copy(sk.KeyID[:], keynum[0:8])
	chk := checksum(sk.KeyID, sk.Key)
	if subtle.ConstantTimeCompare(chk[:], keynum[72:104]) != 1 {
		return nil, ErrPassword
	}
	// 私钥后 32 字节应是公钥；不一致说明文件损坏。
	if !bytes.Equal(ed25519.NewKeyFromSeed(sk.Key.Seed()).Public().(ed25519.PublicKey), sk.Key[32:]) {
		return nil, errors.New("私钥内容不一致（公钥部分与种子不符）")
	}
	return sk, nil
}

func checksum(keyID [8]byte, sk ed25519.PrivateKey) [32]byte {
	h, _ := blake2b.New256(nil)
	h.Write(algEd[:])
	h.Write(keyID[:])
	h.Write(sk)
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

// deriveStream 按 libsodium crypto_pwhash_scryptsalsa208sha256 的参数换算规则（pickparams）
// 把 opslimit/memlimit 换成 scrypt 的 N、r、p，生成 104 字节密钥流。
func deriveStream(password, salt []byte, opslimit, memlimit uint64) ([]byte, error) {
	nLog2, r, p := pickParams(opslimit, memlimit)
	if nLog2 > 24 || p > 16 {
		return nil, fmt.Errorf("私钥 KDF 参数过大（N=2^%d, p=%d），拒绝处理", nLog2, p)
	}
	return scrypt.Key(password, salt, 1<<nLog2, int(r), int(p), 104)
}

func pickParams(opslimit, memlimit uint64) (nLog2 uint, r, p uint64) {
	if opslimit < 32768 {
		opslimit = 32768
	}
	r = 8
	if opslimit < memlimit/32 {
		p = 1
		maxN := opslimit / (r * 4)
		for nLog2 = 1; nLog2 < 63; nLog2++ {
			if uint64(1)<<nLog2 > maxN/2 {
				break
			}
		}
	} else {
		maxN := memlimit / (r * 128)
		for nLog2 = 1; nLog2 < 63; nLog2++ {
			if uint64(1)<<nLog2 > maxN/2 {
				break
			}
		}
		maxrp := (opslimit / 4) / (uint64(1) << nLog2)
		if maxrp > 0x3fffffff {
			maxrp = 0x3fffffff
		}
		p = maxrp / r
	}
	return nLog2, r, p
}

// GenerateKey 生成新的密钥对。password 为空时生成未加密私钥（等同 minisign -W）；
// opslimit/memlimit 为 0 时使用 minisign 默认参数。返回私钥文件内容与公钥。
func GenerateKey(random io.Reader, password []byte, opslimit, memlimit uint64) (string, PublicKey, error) {
	if random == nil {
		random = rand.Reader
	}
	if opslimit == 0 {
		opslimit = DefaultOpsLimit
	}
	if memlimit == 0 {
		memlimit = DefaultMemLimit
	}
	seed := make([]byte, ed25519.SeedSize)
	defer clear(seed)
	var keyID [8]byte
	salt := make([]byte, 32)
	for _, b := range [][]byte{seed, keyID[:], salt} {
		if _, err := io.ReadFull(random, b); err != nil {
			return "", PublicKey{}, err
		}
	}
	sk := ed25519.NewKeyFromSeed(seed)
	defer clear(sk)
	chk := checksum(keyID, sk)
	keynum := make([]byte, 0, 104)
	keynum = append(keynum, keyID[:]...)
	keynum = append(keynum, sk...)
	keynum = append(keynum, chk[:]...)
	defer clear(keynum)

	kdf := kdfNone
	if len(password) > 0 {
		kdf = kdfScrypt
		stream, err := deriveStream(password, salt, opslimit, memlimit)
		if err != nil {
			return "", PublicKey{}, err
		}
		subtle.XORBytes(keynum, keynum, stream)
		clear(stream)
	} else {
		clear(salt)
		opslimit, memlimit = 0, 0
	}
	raw := make([]byte, 0, secretKeyLen)
	raw = append(raw, algEd[:]...)
	raw = append(raw, kdf[:]...)
	raw = append(raw, chkBlake2b[:]...)
	raw = append(raw, salt...)
	raw = binary.LittleEndian.AppendUint64(raw, opslimit)
	raw = binary.LittleEndian.AppendUint64(raw, memlimit)
	raw = append(raw, keynum...)
	comment := "minisign encrypted secret key"
	if kdf == kdfNone {
		comment = "minisign secret key"
	}
	text := untrustedPrefix + comment + "\n" + base64.StdEncoding.EncodeToString(raw) + "\n"
	clear(raw)
	pk := PublicKey{KeyID: keyID, Key: bytes.Clone(sk.Public().(ed25519.PublicKey))}
	return text, pk, nil
}
