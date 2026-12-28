package main

import (
	"context"
	"errors"
	"time"
)

// 只在盘中看当天分时时抢先问备用源。历史日、五日图仍按原顺序取，
// 不为它们占用东财每分钟仅两次的额度。两路都走原来的限速和熔断。
func (s *service) liveMinutes(ctx context.Context, sym string, from, to time.Time) ([]intradayBar, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		bars []intradayBar
		err  error
	}
	primary := make(chan result, 1)
	backup := make(chan result, 1)
	go func() {
		bars, err := s.liveYahooMinutes(ctx, sym, from, to)
		primary <- result{bars, err}
	}()
	timer := time.NewTimer(450 * time.Millisecond)
	defer timer.Stop()
	startBackup := func() {
		go func() {
			bars, err := s.emIntraday(ctx, sym, 1, from, to)
			backup <- result{bars, err}
		}()
	}
	var y, em result
	delay := timer.C
	for primary != nil || backup != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-delay:
			delay = nil
			startBackup()
		case y = <-primary:
			primary = nil
			if y.err == nil && len(y.bars) > 0 {
				return y.bars, nil
			}
			if delay != nil {
				delay = nil
				startBackup()
			}
		case em = <-backup:
			backup = nil
			if em.err == nil {
				// 东财按北京时间整日返回，可能只有别的时段或空数据，不能抢走有效的主源。
				for _, b := range em.bars {
					if b.T >= from.UnixMilli() && b.T <= to.UnixMilli() && b.O > 0 && b.C > 0 && b.H > 0 && b.L > 0 && b.V >= 0 {
						return em.bars, nil
					}
				}
				em.err = errors.New("没有本场分钟线")
			}
		}
	}
	if y.err == nil {
		return y.bars, nil // 刚开盘还没有完整分钟
	}
	return nil, barsError("美股分钟线", y.err, backupErr{"东财", em.err})
}

func (s *service) liveYahooMinutes(ctx context.Context, sym string, from, to time.Time) ([]intradayBar, error) {
	// 同报价合用缓存和在途请求。若报价的短预算不够，令牌桶会立即拒绝（未发请求），
	// 分时可再排一次稍长的队。已经发出去的请求失败时不再打一次 Yahoo。
	_, src, err := s.yahooQuote(ctx, sym, yahooQuoteTTL)
	if errors.Is(err, errLimited) {
		_, src, err = s.yahooQuote(patientFor(ctx, 4*time.Second), sym, yahooQuoteTTL)
	}
	if err != nil {
		return nil, err
	}
	if len(src) > 0 && nyDate(time.Unix(src[0].T, 0)) == nyDate(from) {
		return regularBars(src), nil
	}
	// 开盘瞬间报价还在上一场，按原规则取准确区间。
	return s.yahooIntraday(ctx, sym, "1m", from, to)
}
