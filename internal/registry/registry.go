// Package registry 从插件发布产物（GitHub Release 或本地 dist 目录）生成 registry.json（schema 2）。
//
// 约定：
//   - Release 的 tag 为 <插件名>/vX.Y.Z；
//   - 资产为 <插件名>_<X.Y.Z>_<os>_<arch>.zip，zip 根目录有 plugin.json 与 plugin（Windows 为 plugin.exe）；
//   - 草稿与预发布不进索引；每个插件按版本从新到旧最多保留 Keep 个版本。
package registry

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mistquay/market-thermometer-plugins/sdk/schema"
)

// Platforms 是官方插件发布的平台。
var Platforms = []string{"linux/amd64", "linux/arm64", "windows/amd64", "darwin/arm64"}

// MaxArchive 是单个安装包的上限，与宿主一致。
const MaxArchive = 64 << 20

// Download 是一个平台的安装包。
type Download struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size,omitempty"`
}

// Version 是插件的一个版本。
type Version struct {
	Version         string              `json:"version"`
	ProtocolVersion int                 `json:"protocolVersion"`
	MinHostVersion  string              `json:"minHostVersion,omitempty"`
	ReleasedAt      string              `json:"releasedAt"`
	Notes           string              `json:"notes,omitempty"`
	Downloads       map[string]Download `json:"downloads"`
}

// Plugin 是索引中的一个插件。Version 与 Downloads 平铺最新版本，兼容 schema 1 的老主程序。
type Plugin struct {
	ID              string              `json:"id"`
	Name            string              `json:"name"`
	Kind            string              `json:"kind"`
	Label           string              `json:"label"`
	Description     string              `json:"description,omitempty"`
	Author          string              `json:"author,omitempty"`
	Category        string              `json:"category,omitempty"`
	UIModule        string              `json:"uiModule,omitempty"`
	Icon            string              `json:"icon,omitempty"`
	Tags            []string            `json:"tags,omitempty"`
	Recommended     bool                `json:"recommended,omitempty"`
	Runtime         string              `json:"runtime"`
	ProtocolVersion int                 `json:"protocolVersion"`
	Provides        []string            `json:"provides,omitempty"`
	Markets         []string            `json:"markets,omitempty"`
	Versions        []Version           `json:"versions"`
	Version         string              `json:"version"`
	Downloads       map[string]Download `json:"downloads"`
}

// Registry 是 registry.json。
type Registry struct {
	Schema      int      `json:"schema"`
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Serial      int64    `json:"serial"`
	UpdatedAt   string   `json:"updatedAt"`
	Plugins     []Plugin `json:"plugins"`
}

// Asset 是 Release 中的一个文件。
type Asset struct {
	Name string
	URL  string // 匿名可下载的 HTTPS 地址
	Size int64
}

// Release 是一次发布。
type Release struct {
	Tag         string
	PublishedAt time.Time
	HTMLURL     string
	Draft       bool
	Prerelease  bool
	Assets      []Asset
}

// Fetcher 下载一个安装包。
type Fetcher func(ctx context.Context, url string) ([]byte, error)

// Options 是索引的元信息。
type Options struct {
	ID          string
	Name        string
	Description string
	Serial      int64
	UpdatedAt   time.Time
	Keep        int // 每个插件保留的版本数，0 为 5
	Logf        func(format string, args ...any)
}

var (
	tagRe   = regexp.MustCompile(`^([a-z0-9_-]{1,40})/v(\d+\.\d+\.\d+)$`)
	assetRe = regexp.MustCompile(`^([a-z0-9_-]{1,40})_(\d+\.\d+\.\d+)_(linux|windows|darwin)_(amd64|arm64)\.zip$`)
)

// ParseTag 解析 <插件名>/vX.Y.Z。
func ParseTag(tag string) (name, version string, ok bool) {
	m := tagRe.FindStringSubmatch(tag)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// AssetName 返回某平台安装包的文件名。
func AssetName(name, version, platform string) string {
	return name + "_" + version + "_" + strings.ReplaceAll(platform, "/", "_") + ".zip"
}

// manifest 是 plugin.json 中索引用到的字段。
type manifest struct {
	Name            string   `json:"name"`
	Kind            string   `json:"kind"`
	Version         string   `json:"version"`
	Label           string   `json:"label"`
	Author          string   `json:"author"`
	Category        string   `json:"category"`
	UIModule        string   `json:"uiModule"`
	Icon            string   `json:"icon"`
	Tags            []string `json:"tags"`
	Recommended     bool     `json:"recommended"`
	Runtime         string   `json:"runtime"`
	Entry           string   `json:"entry"`
	Description     string   `json:"description"`
	ProtocolVersion int      `json:"protocolVersion"`
	MinHostVersion  string   `json:"minHostVersion"`
	Provides        []string `json:"provides"`
	Markets         []string `json:"markets"`
}

type built struct {
	m   manifest
	ver Version
}

// Build 生成索引。任何一个进索引的安装包不完整或与 tag 不一致都返回错误（宁可不发布，也不发布坏索引）。
func Build(ctx context.Context, releases []Release, fetch Fetcher, opts Options) (*Registry, error) {
	if opts.Keep <= 0 {
		opts.Keep = 5
	}
	logf := opts.Logf
	if logf == nil {
		logf = func(string, ...any) {}
	}
	if opts.Serial < 1 {
		return nil, errors.New("serial 必须 ≥ 1")
	}
	byName := map[string][]built{}
	for _, rel := range releases {
		name, ver, ok := ParseTag(rel.Tag)
		switch {
		case !ok:
			logf("跳过 %s：tag 不是 <插件名>/vX.Y.Z", rel.Tag)
			continue
		case rel.Draft || rel.Prerelease:
			logf("跳过 %s：草稿或预发布", rel.Tag)
			continue
		}
		b, err := buildVersion(ctx, rel, name, ver, fetch)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", rel.Tag, err)
		}
		byName[name] = append(byName[name], b)
	}
	reg := &Registry{Schema: 2, ID: opts.ID, Name: opts.Name, Description: opts.Description,
		Serial: opts.Serial, UpdatedAt: opts.UpdatedAt.UTC().Format(time.RFC3339), Plugins: []Plugin{}}
	for name, list := range byName {
		slices.SortFunc(list, func(a, b built) int { return compareVersion(b.ver.Version, a.ver.Version) })
		for i := 1; i < len(list); i++ {
			if list[i].ver.Version == list[i-1].ver.Version {
				return nil, fmt.Errorf("%s 有重复版本 %s", name, list[i].ver.Version)
			}
		}
		latest := list[0].m
		var versions []Version
		for _, b := range list {
			if b.m.Kind != latest.Kind {
				logf("跳过 %s %s：kind %s 与最新版本 %s 不同", name, b.ver.Version, b.m.Kind, latest.Kind)
				continue
			}
			if len(versions) < opts.Keep {
				versions = append(versions, b.ver)
			}
		}
		label := latest.Label
		if label == "" {
			label = latest.Name
		}
		reg.Plugins = append(reg.Plugins, Plugin{
			ID: latest.Kind + "/" + latest.Name, Name: latest.Name, Kind: latest.Kind, Label: label,
			Description: latest.Description, Author: latest.Author, Category: latest.Category,
			UIModule: latest.UIModule, Icon: latest.Icon, Tags: latest.Tags, Recommended: latest.Recommended,
			Runtime: "binary", ProtocolVersion: versions[0].ProtocolVersion, Provides: latest.Provides, Markets: latest.Markets,
			Versions: versions, Version: versions[0].Version, Downloads: versions[0].Downloads,
		})
	}
	slices.SortFunc(reg.Plugins, func(a, b Plugin) int { return strings.Compare(a.ID, b.ID) })
	raw, err := Marshal(reg)
	if err != nil {
		return nil, err
	}
	if err := schema.ValidateJSON(schema.Registry, "", raw); err != nil {
		return nil, err
	}
	return reg, nil
}

func buildVersion(ctx context.Context, rel Release, name, ver string, fetch Fetcher) (built, error) {
	var out built
	downloads := map[string]Download{}
	var mfRaw []byte
	for _, a := range rel.Assets {
		m := assetRe.FindStringSubmatch(a.Name)
		if m == nil {
			continue
		}
		if m[1] != name || m[2] != ver {
			return out, fmt.Errorf("资产 %s 与 tag 的插件名或版本不一致", a.Name)
		}
		if !strings.HasPrefix(a.URL, "https://") {
			return out, fmt.Errorf("资产 %s 的下载地址不是 HTTPS", a.Name)
		}
		platform := m[3] + "/" + m[4]
		data, err := fetch(ctx, a.URL)
		if err != nil {
			return out, fmt.Errorf("下载 %s：%w", a.Name, err)
		}
		if len(data) > MaxArchive {
			return out, fmt.Errorf("%s 超过 %dMB", a.Name, MaxArchive>>20)
		}
		raw, err := checkArchive(data, platform)
		if err != nil {
			return out, fmt.Errorf("%s：%w", a.Name, err)
		}
		if mfRaw == nil {
			mfRaw = raw
		} else if !bytes.Equal(mfRaw, raw) {
			return out, fmt.Errorf("%s 中的 plugin.json 与其他平台不一致", a.Name)
		}
		sum := sha256.Sum256(data)
		downloads[platform] = Download{URL: a.URL, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(data))}
	}
	if len(downloads) == 0 {
		return out, errors.New("没有任何平台的安装包")
	}
	if err := schema.ValidateJSON(schema.Manifest, "", mfRaw); err != nil {
		return out, fmt.Errorf("plugin.json %w", err)
	}
	var mf manifest
	if err := json.Unmarshal(mfRaw, &mf); err != nil {
		return out, fmt.Errorf("plugin.json 格式错误：%w", err)
	}
	if mf.Name != name || mf.Version != ver {
		return out, fmt.Errorf("plugin.json 的 %s %s 与 tag 不一致", mf.Name, mf.Version)
	}
	if mf.Runtime != "" && mf.Runtime != "binary" {
		return out, fmt.Errorf("官方源只收静态二进制插件，plugin.json 的 runtime 为 %q", mf.Runtime)
	}
	if mf.Entry != "" {
		return out, errors.New("plugin.json 不能设置 entry：二进制固定为 plugin / plugin.exe")
	}
	out.m = mf
	out.ver = Version{Version: ver, ProtocolVersion: max(mf.ProtocolVersion, 1), MinHostVersion: mf.MinHostVersion,
		ReleasedAt: rel.PublishedAt.UTC().Format(time.RFC3339), Downloads: downloads}
	if strings.HasPrefix(rel.HTMLURL, "https://") {
		out.ver.Notes = rel.HTMLURL
	}
	return out, nil
}

// checkArchive 检查安装包布局（与宿主安装器一致），返回 plugin.json 原文。
func checkArchive(data []byte, platform string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("不是合法 zip：%w", err)
	}
	bin := "plugin"
	if strings.HasPrefix(platform, "windows/") {
		bin = "plugin.exe"
	}
	var mf []byte
	hasBin := false
	for _, f := range zr.File {
		if strings.Contains(f.Name, "..") || strings.HasPrefix(f.Name, "/") || strings.Contains(f.Name, "\\") {
			return nil, fmt.Errorf("包含非法路径 %q", f.Name)
		}
		switch f.Name {
		case bin:
			hasBin = true
		case "plugin.json":
			rc, err := f.Open()
			if err != nil {
				return nil, err
			}
			mf, err = io.ReadAll(io.LimitReader(rc, 1<<20))
			rc.Close()
			if err != nil {
				return nil, err
			}
		}
	}
	if mf == nil {
		return nil, errors.New("根目录缺少 plugin.json")
	}
	if !hasBin {
		return nil, fmt.Errorf("根目录缺少 %s", bin)
	}
	return mf, nil
}

// Marshal 输出带缩进、结尾换行的 JSON（签名针对的就是这份字节）。
func Marshal(reg *Registry) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(reg); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// compareVersion 比较 X.Y.Z。
func compareVersion(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	for i := range 3 {
		x, _ := strconv.Atoi(at(pa, i))
		y, _ := strconv.Atoi(at(pb, i))
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

func at(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return "0"
}

// TrustedComment 返回签名文件中的可信注释（宿主可据此在验签后读取 serial）。
func TrustedComment(reg *Registry) string {
	return fmt.Sprintf("schema:%d id:%s serial:%d updatedAt:%s file:registry.json", reg.Schema, reg.ID, reg.Serial, reg.UpdatedAt)
}
