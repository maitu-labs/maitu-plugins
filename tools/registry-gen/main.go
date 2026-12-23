// registry-gen 从 GitHub Release（或本地 dist 目录）生成插件源索引 registry.json（schema 2）。
//
// 线上（pages.yml）：
//
//	go run ./tools/registry-gen -repo maitu-labs/maitu-plugins \
//	    -previous https://maitu-labs.github.io/maitu-plugins/registry.json -out site/registry.json
//
// 本地演练（ci.yml，不访问网络）：
//
//	go run ./tools/registry-gen -local-dir dist -local-base-url https://example.invalid/download -serial 1 -out dist/registry.json
//
// serial 取线上已发布索引的 serial 加 1（线上返回 404 时从 1 开始）；读取线上索引出现其他错误时直接失败，
// 不会悄悄从 1 重来（否则宿主的防回放会拒收之后的所有索引）。签名由 tools/mtsign 单独完成。
//
// -min-serial 是 serial 的下限：插件源换了地址，新地址上还没有索引（404）时，serial 不能从 1 重来，
// 要接着旧地址的往上走。pages.yml 里写的下限是旧地址最后一次发布的 serial 加 1。
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/maitu-labs/maitu-plugins/internal/registry"
)

func main() {
	log.SetFlags(0)
	log.SetPrefix("registry-gen: ")
	var (
		repo         = flag.String("repo", "", "GitHub 仓库 owner/name（线上模式）")
		previous     = flag.String("previous", "", "线上已发布的 registry.json 地址，用于递增 serial")
		serial       = flag.Int64("serial", 0, "直接指定 serial（本地演练用）")
		minSerial    = flag.Int64("min-serial", 0, "serial 下限：算出来的值更小时用下限（换插件源地址后防止从 1 重来）")
		out          = flag.String("out", "registry.json", "输出文件")
		keep         = flag.Int("keep", 5, "每个插件保留的版本数")
		id           = flag.String("id", "official", "插件源 ID")
		name         = flag.String("name", "market-thermometer 官方插件源", "插件源名称")
		desc         = flag.String("description", "官方插件，CI 构建并用 minisign 签名", "插件源说明")
		localDir     = flag.String("local-dir", "", "本地 dist 目录（本地演练模式，按文件名推断 tag）")
		localBaseURL = flag.String("local-base-url", "https://example.invalid/download", "本地演练模式下写进索引的下载地址前缀")
	)
	flag.Parse()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()

	client := &http.Client{Timeout: 2 * time.Minute}
	var (
		releases []registry.Release
		fetch    registry.Fetcher
		err      error
	)
	switch {
	case *localDir != "":
		releases, err = localReleases(*localDir, *localBaseURL)
		fetch = localFetcher(*localDir, *localBaseURL)
	case *repo != "":
		releases, err = githubReleases(ctx, client, *repo)
		fetch = httpFetcher(client)
	default:
		log.Fatal("需要 -repo 或 -local-dir")
	}
	if err != nil {
		log.Fatal(err)
	}
	if *serial == 0 {
		*serial, err = nextSerial(ctx, client, *previous, *minSerial)
		if err != nil {
			log.Fatal(err)
		}
	}
	reg, err := registry.Build(ctx, releases, fetch, registry.Options{
		ID: *id, Name: *name, Description: *desc, Serial: *serial, UpdatedAt: time.Now(), Keep: *keep,
		Logf: log.Printf,
	})
	if err != nil {
		log.Fatal(err)
	}
	raw, err := registry.Marshal(reg)
	if err != nil {
		log.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(*out), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(*out, raw, 0o644); err != nil {
		log.Fatal(err)
	}
	for _, p := range reg.Plugins {
		vs := make([]string, 0, len(p.Versions))
		for _, v := range p.Versions {
			vs = append(vs, v.Version)
		}
		log.Printf("%s：%s", p.ID, strings.Join(vs, ", "))
	}
	log.Printf("已写入 %s（serial %d，%d 个插件）", *out, reg.Serial, len(reg.Plugins))
	// 供签名步骤使用的可信注释。
	if path := os.Getenv("GITHUB_OUTPUT"); path != "" {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "serial=%d\ntrusted_comment=%s\n", reg.Serial, registry.TrustedComment(reg))
			f.Close()
		}
	}
}

// nextSerial 算出这次发布用的 serial：线上 serial 加 1，比下限小时用下限。读取线上索引失败时返回错误，不用下限顶替。
func nextSerial(ctx context.Context, c *http.Client, previous string, minSerial int64) (int64, error) {
	prev, err := previousSerial(ctx, c, previous)
	if err != nil {
		return 0, err
	}
	next := prev + 1
	if next < minSerial {
		log.Printf("serial %d 小于下限 %d，改用下限", next, minSerial)
		next = minSerial
	}
	return next, nil
}

// previousSerial 读取线上索引的 serial：地址为空或 404 时返回 0。
func previousSerial(ctx context.Context, c *http.Client, u string) (int64, error) {
	if u == "" {
		return 0, nil
	}
	// GitHub Pages 的 CDN 会缓存约 10 分钟；带上唯一的查询参数绕过缓存，
	// 否则连续两次发布可能读到旧 serial，生成重复的 serial。
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+sep+"nocache="+strconv.FormatInt(time.Now().UnixNano(), 10), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := c.Do(req)
	if err != nil {
		return 0, fmt.Errorf("读取线上索引失败（不会从 1 重新计数，请重试）：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		log.Printf("线上还没有索引（404），serial 从 1 开始")
		return 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("读取线上索引返回 HTTP %d（不会从 1 重新计数，请重试）", resp.StatusCode)
	}
	var prev struct {
		Serial int64 `json:"serial"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&prev); err != nil {
		return 0, fmt.Errorf("线上索引格式错误：%w", err)
	}
	if prev.Serial < 1 {
		return 0, errors.New("线上索引没有有效的 serial")
	}
	log.Printf("线上索引 serial %d", prev.Serial)
	return prev.Serial, nil
}

func githubReleases(ctx context.Context, c *http.Client, repo string) ([]registry.Release, error) {
	var out []registry.Release
	for page := 1; page <= 20; page++ {
		u := fmt.Sprintf("https://api.github.com/repos/%s/releases?per_page=100&page=%d", repo, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		var list []struct {
			TagName     string    `json:"tag_name"`
			Draft       bool      `json:"draft"`
			Prerelease  bool      `json:"prerelease"`
			PublishedAt time.Time `json:"published_at"`
			HTMLURL     string    `json:"html_url"`
			Assets      []struct {
				Name string `json:"name"`
				URL  string `json:"browser_download_url"`
				Size int64  `json:"size"`
			} `json:"assets"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&list)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("列出 Release 返回 HTTP %d", resp.StatusCode)
		}
		if err != nil {
			return nil, fmt.Errorf("解析 Release 列表：%w", err)
		}
		for _, r := range list {
			rel := registry.Release{Tag: r.TagName, Draft: r.Draft, Prerelease: r.Prerelease, PublishedAt: r.PublishedAt, HTMLURL: r.HTMLURL}
			for _, a := range r.Assets {
				rel.Assets = append(rel.Assets, registry.Asset{Name: a.Name, URL: a.URL, Size: a.Size})
			}
			out = append(out, rel)
		}
		if len(list) < 100 {
			return out, nil
		}
	}
	return out, nil
}

func httpFetcher(c *http.Client) registry.Fetcher {
	return func(ctx context.Context, u string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		// 匿名下载：宿主拉取时也不带凭据，这里顺便验证公开可下载。
		resp, err := c.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, registry.MaxArchive+1))
		if err != nil {
			return nil, err
		}
		return data, nil
	}
}

var localAsset = regexp.MustCompile(`^([a-z0-9_-]{1,40})_(\d+\.\d+\.\d+)_(linux|windows|darwin)_(amd64|arm64)\.zip$`)

// localReleases 按 dist 目录里的文件名推断 Release（本地演练模式）。
func localReleases(dir, base string) ([]registry.Release, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byTag := map[string]*registry.Release{}
	var order []string
	for _, e := range entries {
		m := localAsset.FindStringSubmatch(e.Name())
		if m == nil {
			continue
		}
		tag := m[1] + "/v" + m[2]
		rel := byTag[tag]
		if rel == nil {
			rel = &registry.Release{Tag: tag, PublishedAt: time.Now()}
			byTag[tag] = rel
			order = append(order, tag)
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		rel.Assets = append(rel.Assets, registry.Asset{Name: e.Name(), URL: localURL(base, tag, e.Name()), Size: info.Size()})
	}
	out := make([]registry.Release, 0, len(order))
	for _, t := range order {
		out = append(out, *byTag[t])
	}
	return out, nil
}

func localURL(base, tag, file string) string {
	return strings.TrimRight(base, "/") + "/" + url.PathEscape(tag) + "/" + file
}

func localFetcher(dir, base string) registry.Fetcher {
	prefix := strings.TrimRight(base, "/") + "/"
	return func(_ context.Context, u string) ([]byte, error) {
		rest := strings.TrimPrefix(u, prefix)
		if rest == u {
			return nil, fmt.Errorf("不是本地演练地址：%s", u)
		}
		file := rest[strings.LastIndex(rest, "/")+1:]
		return os.ReadFile(filepath.Join(dir, file))
	}
}
