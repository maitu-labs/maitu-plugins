package main

import (
	"context"
	"errors"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 最近一场的 1 分钟图与报价共用请求。盘前、周末仅复用已有报价，历史图按区间取。
// 报价请求失败就转备用源，只有成功但日期不符（如刚开盘）才再按区间取。
func (s *service) yahooMinutes(ctx context.Context, sym, period string, now, from, to time.Time) ([]intradayBar, error) {
	latest := latestSessionDate(now)
	if period == "1m" && nyDate(from) == latest && nyDate(to) == latest &&
		(latest == nyDate(now) || s.yahooQuoteInHand(sym, yahooQuoteTTL)) {
		_, src, err := s.yahooQuote(ctx, sym, yahooQuoteTTL)
		if err != nil {
			return nil, err
		}
		if len(src) > 0 && nyDate(time.Unix(src[0].T, 0)) == latest {
			return regularBars(src), nil
		}
	}
	return s.yahooIntraday(ctx, sym, period, from, to)
}

// 备用数据已按请求范围和有效价格过滤并排序。最新场次按请求截止点核对，
// 收盘后用收盘时刻。按分钟起点计，允许上一根完整 K 线，1 分钟图容许 5 分钟延迟。
func usableBackup(bars []intradayBar, minutes int, now, to time.Time) bool {
	if len(bars) == 0 {
		return false
	}
	if nyDate(to) != latestSessionDate(now) {
		return true
	}
	period := time.Duration(minutes) * time.Minute
	earliest := min(to.Add(-5*time.Minute).UnixMilli(), to.Truncate(period).Add(-period).UnixMilli())
	return bars[len(bars)-1].T >= earliest
}

func (s *service) minuteError(yahoo, backup error, pending bool) error {
	// 单源 429 由各自熔断器拦住；只有两边都限流时才让宿主暂停整个分钟线方法。
	now := s.f.now()
	remaining := func(u *upstream) time.Duration {
		u.mu.Lock()
		defer u.mu.Unlock()
		return u.limitedUntil.Sub(now)
	}
	y, em := remaining(s.yahoo), remaining(s.emHis)
	if left := min(y, em); left > 0 {
		return mtplugin.RateLimited("美股分钟线：上游限流", int((left+time.Second-1)/time.Second), "")
	}
	if y <= 0 && pending {
		return mtplugin.NewError(mtplugin.CodeServerError, "美股分钟线：正在等 Yahoo 报价", map[string]int{"retryAfterSec": 3})
	}
	if y <= 0 && errors.Is(yahoo, errLimited) {
		return barsError("美股分钟线", yahoo, backupErr{"东财", backup})
	}
	if em <= 0 && errors.Is(backup, errLimited) {
		return mtplugin.NewError(mtplugin.CodeServerError, "美股分钟线：正在等东财的额度", map[string]int{"retryAfterSec": 3})
	}
	if y > 0 || em > 0 {
		return mtplugin.NewError(mtplugin.CodeServerError, "美股分钟线暂未取到", nil)
	}
	if backup == nil || errors.Is(yahoo, context.DeadlineExceeded) || errors.Is(backup, context.DeadlineExceeded) {
		return mtplugin.NewError(mtplugin.CodeServerError, "美股分钟线暂未取到，稍后重试", nil)
	}
	return barsError("美股分钟线", yahoo, backupErr{"东财", backup})
}
