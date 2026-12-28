package main

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/maitu-labs/maitu-plugins/sdk/go/mtplugin"
)

// 当天分时先复用报价，再用剩余时间问东财。东财每分钟仅两次，不能抢跑。
func (s *service) liveMinutes(ctx context.Context, sym string, from, to time.Time) ([]intradayBar, error) {
	yctx, cancel := context.WithTimeout(ctx, limiterWait)
	_, src, err := s.yahooQuote(yctx, sym, yahooQuoteTTL)
	if err == nil {
		if len(src) > 0 && nyDate(time.Unix(src[0].T, 0)) == nyDate(from) {
			cancel()
			return regularBars(src), nil
		}
		// 开盘瞬间报价还在上一场，按原规则取准确区间。
		var bars []intradayBar
		bars, err = s.yahooIntraday(yctx, sym, "1m", from, to)
		if err == nil {
			cancel()
			return bars, nil
		}
	}
	cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	bars, backupErr := s.emIntraday(ctx, sym, 1, from, to)
	if backupErr == nil {
		for _, b := range bars {
			if b.T >= max(from.UnixMilli(), to.Add(-5*time.Minute).UnixMilli()) && b.T <= to.UnixMilli() &&
				b.O > 0 && b.C > 0 && b.H > 0 && b.L > 0 && b.V >= 0 {
				return bars, nil
			}
		}
	}
	for _, e := range []error{err, backupErr} {
		var ue *upstreamError
		if errors.As(e, &ue) && ue.status == http.StatusTooManyRequests {
			return nil, asRPCError("美股分钟线", e)
		}
	}
	return nil, mtplugin.NewError(mtplugin.CodeServerError, "美股分钟线暂未取到，几秒后再试", map[string]int{"retryAfterSec": 3})
}
