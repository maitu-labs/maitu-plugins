// pluginpack 构建并打包一个插件：CGO_ENABLED=0 -trimpath 静态编译，打成宿主安装器认的 zip。
//
//	go run ./tools/pluginpack -plugin hello [-targets linux/amd64,linux/arm64] [-tag hello/v0.1.0] [-out dist]
//
// zip 根目录：plugin（Windows 为 plugin.exe）、plugin.json、LICENSE、README.md（插件目录有则带上）。
// 文件名 <插件名>_<版本>_<os>_<arch>.zip，同时追加 SHA256SUMS。Linux 产物会检查是静态 ELF
// （没有 PT_INTERP、没有动态段），宿主会拒绝动态链接的插件。
package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var allTargets = []string{"linux/amd64", "linux/arm64", "windows/amd64", "darwin/arm64"}

var nameRe = regexp.MustCompile(`^[a-z0-9_-]{1,40}$`)
var versionRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

func main() {
	log.SetFlags(0)
	log.SetPrefix("pluginpack: ")
	plugin := flag.String("plugin", "", "插件目录名（plugins/<名>）")
	targets := flag.String("targets", strings.Join(allTargets, ","), "逗号分隔的 os/arch")
	tag := flag.String("tag", "", "可选：发布 tag（<插件名>/vX.Y.Z），必须与 plugin.json 一致")
	out := flag.String("out", "dist", "输出目录")
	flag.Parse()
	if !nameRe.MatchString(*plugin) {
		log.Fatalf("插件名 %q 不合法", *plugin)
	}
	dir := filepath.Join("plugins", *plugin)
	mfRaw, err := os.ReadFile(filepath.Join(dir, "plugin.json"))
	if err != nil {
		log.Fatal(err)
	}
	var mf struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Runtime string `json:"runtime"`
		Entry   string `json:"entry"`
	}
	if err := json.Unmarshal(mfRaw, &mf); err != nil {
		log.Fatalf("plugin.json：%v", err)
	}
	switch {
	case mf.Name != *plugin:
		log.Fatalf("plugin.json 的 name %q 与目录名 %q 不一致", mf.Name, *plugin)
	case !versionRe.MatchString(mf.Version):
		log.Fatalf("plugin.json 的 version %q 不是 X.Y.Z", mf.Version)
	case mf.Runtime != "binary":
		log.Fatalf("官方插件的 runtime 必须是 binary（实际 %q）", mf.Runtime)
	case mf.Entry != "":
		log.Fatal("plugin.json 不能设置 entry：二进制固定为 plugin / plugin.exe")
	}
	if *tag != "" && *tag != mf.Name+"/v"+mf.Version {
		log.Fatalf("tag %q 与 plugin.json（%s %s）不一致：先改 plugin.json 的 version 再打 tag", *tag, mf.Name, mf.Version)
	}
	license, err := os.ReadFile("LICENSE")
	if err != nil {
		log.Fatal(err)
	}
	readme, _ := os.ReadFile(filepath.Join(dir, "README.md"))
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatal(err)
	}
	tmp, err := os.MkdirTemp("", "pluginpack-")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(tmp)

	var sums strings.Builder
	for _, t := range strings.Split(*targets, ",") {
		t = strings.TrimSpace(t)
		goos, goarch, ok := strings.Cut(t, "/")
		if !ok || !contains(allTargets, t) {
			log.Fatalf("不支持的平台 %q", t)
		}
		bin := "plugin"
		if goos == "windows" {
			bin = "plugin.exe"
		}
		binPath := filepath.Join(tmp, goos+"_"+goarch, bin)
		cmd := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -buildid=", "-o", binPath, "./"+filepath.ToSlash(dir))
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOOS="+goos, "GOARCH="+goarch)
		cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
		if err := cmd.Run(); err != nil {
			log.Fatalf("构建 %s 失败：%v", t, err)
		}
		binData, err := os.ReadFile(binPath)
		if err != nil {
			log.Fatal(err)
		}
		if goos == "linux" {
			if err := checkStaticELF(binPath); err != nil {
				log.Fatalf("%s：%v", t, err)
			}
		}
		zipName := fmt.Sprintf("%s_%s_%s_%s.zip", mf.Name, mf.Version, goos, goarch)
		data, err := buildZip([]zipEntry{
			{bin, binData, 0o755},
			{"plugin.json", mfRaw, 0o644},
			{"LICENSE", license, 0o644},
			{"README.md", readme, 0o644},
		})
		if err != nil {
			log.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(*out, zipName), data, 0o644); err != nil {
			log.Fatal(err)
		}
		sum := sha256.Sum256(data)
		fmt.Fprintf(&sums, "%s  %s\n", hex.EncodeToString(sum[:]), zipName)
		log.Printf("%s（%d KB）", zipName, len(data)>>10)
	}
	f, err := os.OpenFile(filepath.Join(*out, "SHA256SUMS"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		log.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(sums.String()); err != nil {
		log.Fatal(err)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// checkStaticELF 确认是静态链接的 ELF：没有解释器段（PT_INTERP），也没有动态段。
func checkStaticELF(path string) error {
	f, err := elf.Open(path)
	if err != nil {
		return fmt.Errorf("不是 ELF：%w", err)
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return fmt.Errorf("是动态链接的可执行文件（有 PT_INTERP），必须 CGO_ENABLED=0 静态编译")
		}
		if p.Type == elf.PT_DYNAMIC {
			return fmt.Errorf("有动态段（PT_DYNAMIC），必须静态编译")
		}
	}
	return nil
}

type zipEntry struct {
	name string
	data []byte
	mode os.FileMode
}

// buildZip 生成可复现的 zip（固定时间戳，按给定顺序），跳过空内容的可选文件。
func buildZip(entries []zipEntry) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	mtime := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, e := range entries {
		if len(e.data) == 0 {
			continue
		}
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate, Modified: mtime}
		h.SetMode(e.mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(e.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
