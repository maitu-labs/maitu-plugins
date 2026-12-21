package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// 腾讯个股资讯：proxy.finance.qq.com/ifzqgtimg/appstock/news/info/search?symbol=usAAPL.OQ&page=1&n=30&type=2。
// 实测（2026-12-21）：要带交易所后缀；time 是北京时间；按名称关键词匹配，不是按代码（ACU 返回的多是印度 ACME Solar）。
// 插件不做相关性过滤，原样交回；腾讯自己标的标题提及（title_mention，如 "sz002416,usAAPL"）转成标准代码放进 mentions，
// 宿主过滤时优先用它。

const (
	newsFetchN       = 30
	newsLimitMax     = 30
	newsLimitDefault = 20
	newsMentionsMax  = 20
)

type newsParams struct {
	Market string `json:"market"`
	Symbol string `json:"symbol"`
	Limit  int    `json:"limit"`
}

type newsItem struct {
	ID          string   `json:"id"`
	Title       string   `json:"title"`
	URL         string   `json:"url,omitempty"`
	Source      string   `json:"source,omitempty"`
	PublishedAt int64    `json:"publishedAt"`
	Lang        string   `json:"lang"`
	Mentions    []string `json:"mentions,omitempty"`
}

type newsQuery struct {
	NameCn string `json:"nameCn,omitempty"`
	Symbol string `json:"symbol"`
}

type newsResult struct {
	Items []newsItem `json:"items"`
	Query newsQuery  `json:"query"`
}

type newsCached struct {
	items  []newsItem
	nameCn string
}

// newsList：有 10 分钟内的缓存直接答；没有就后台现取，最多等 3 秒。
func (s *service) newsList(ctx context.Context, req newsParams) (newsResult, error) {
	if err := checkMarket(req.Market); err != nil {
		return newsResult{}, err
	}
	sym := normalizeSymbol(req.Symbol)
	if sym == "" {
		return newsResult{}, invalid(fmt.Sprintf("代码 %q 不合法", truncate(req.Symbol, 40)))
	}
	limit := req.Limit
	if limit == 0 {
		limit = newsLimitDefault
	}
	if limit < 1 || limit > newsLimitMax {
		return newsResult{}, invalid(fmt.Sprintf("limit 须为 1–%d", newsLimitMax))
	}
	res := newsResult{Items: []newsItem{}, Query: newsQuery{Symbol: req.Symbol}}
	if _, isIndex := indexOf(sym); isIndex {
		return res, nil // 指数没有个股资讯
	}
	c, err := s.research.news.get(ctx, sym, s.f.now, s.research.fastWait, func(bctx context.Context) (newsCached, time.Duration, error) {
		c, err := s.fetchNews(bctx, sym)
		return c, newsTTL, err
	})
	if err != nil {
		return newsResult{}, slowError("美股资讯", s.tNews.host, err)
	}
	res.Items = append(res.Items, c.items[:min(limit, len(c.items))]...)
	res.Query.NameCn = c.nameCn
	return res, nil
}

func (s *service) fetchNews(ctx context.Context, sym string) (newsCached, error) {
	// 交易所后缀：先看已经学到的（官方目录、报价轮询）；不知道时用独立限速桶问一次腾讯报价，不占报价的令牌。
	v := s.venues.get(sym)
	if v == venueUnknown {
		if _, err := s.tencentQuotesVia(patient(ctx), s.qtAux, []string{sym}); err != nil {
			return newsCached{}, err
		}
		v = s.venues.get(sym)
	}
	code := tencentKlineCode(sym, v)
	if code == "" {
		return newsCached{}, fmt.Errorf("不知道 %s 在哪个交易所，腾讯资讯查不了", sym)
	}
	q := url.Values{}
	q.Set("symbol", code)
	q.Set("page", "1")
	q.Set("n", fmt.Sprint(newsFetchN))
	q.Set("type", "2")
	body, err := s.f.get(patient(ctx), s.tNews, "/ifzqgtimg/appstock/news/info/search?"+q.Encode())
	if err != nil {
		return newsCached{}, err
	}
	items, err := parseTencentNews(body)
	if err != nil {
		s.f.markBad(s.tNews)
		return newsCached{}, err
	}
	cn, _ := s.names.get(sym)
	return newsCached{items: items, nameCn: truncate(cn, 100)}, nil
}

func parseTencentNews(body []byte) ([]newsItem, error) {
	var r struct {
		Code int `json:"code"`
		Data *struct {
			Data []struct {
				Time         string `json:"time"`
				ID           any    `json:"id"`
				Title        string `json:"title"`
				URL          string `json:"url"`
				Src          string `json:"src"`
				TitleMention string `json:"title_mention"`
			} `json:"data"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("腾讯资讯返回不是合法 JSON")
	}
	if r.Code != 0 || r.Data == nil {
		return nil, fmt.Errorf("腾讯资讯返回格式不对（code %d）", r.Code)
	}
	out := []newsItem{}
	seen := map[string]bool{}
	for _, x := range r.Data.Data {
		id := strings.TrimSpace(fmt.Sprint(x.ID))
		title := cleanText(x.Title, 200)
		if x.ID == nil || id == "" || len(id) > 200 || seen[id] || title == "" {
			continue
		}
		t, err := time.ParseInLocation(time.DateTime, strings.TrimSpace(x.Time), shLoc)
		if err != nil || t.Unix() <= 0 {
			continue
		}
		seen[id] = true
		out = append(out, newsItem{
			ID: id, Title: title, URL: safeURL(x.URL), Source: cleanText(x.Src, 40),
			PublishedAt: t.UnixMilli(), Lang: "zh", Mentions: tencentMentions(x.TitleMention),
		})
		if len(out) >= newsLimitMax {
			break
		}
	}
	return out, nil
}

// cleanText 去掉控制字符和首尾空白（腾讯的来源名里实测有零宽字符），按字数截断。
func cleanText(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f || (r >= 0x200b && r <= 0x200f) || r == 0xfeff {
			return -1
		}
		return r
	}, s)
	return truncate(strings.TrimSpace(s), n)
}

// safeURL 只放行 http/https 链接，其余返回空串（不交回）。
func safeURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || len(raw) > 2000 {
		return ""
	}
	return raw
}

var (
	mentionCN = regexp.MustCompile(`^(sh|sz|bj)(\d{6})$`)
	mentionHK = regexp.MustCompile(`^hk(\d{5})$`)
	mentionUS = regexp.MustCompile(`^us([A-Za-z0-9][A-Za-z0-9.-]{0,15})$`)
)

// tencentMentions 把腾讯的 title_mention（sz002416,usAAPL,hk09988,pt02GN2210）转成标准代码：
// A 股 002416.SZ，港股 09988.HK，美股 AAPL；板块（pt）、指数（cs）等其余写法丢掉。去重，最多 20 个。
func tencentMentions(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		var code string
		if m := mentionCN.FindStringSubmatch(part); m != nil {
			code = m[2] + "." + strings.ToUpper(m[1])
		} else if m := mentionHK.FindStringSubmatch(part); m != nil {
			code = m[1] + ".HK"
		} else if m := mentionUS.FindStringSubmatch(part); m != nil {
			code = strings.ToUpper(m[1])
		}
		if code == "" || seen[code] || !symbolRE.MatchString(code) || strings.HasPrefix(code, "^") {
			continue
		}
		seen[code] = true
		out = append(out, code)
		if len(out) >= newsMentionsMax {
			break
		}
	}
	return out
}
