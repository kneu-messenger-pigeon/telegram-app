package main

import (
	"fmt"
	"github.com/VictoriaMetrics/metrics"
	"sync/atomic"
)

var (
	OnErrorCount         = metrics.NewCounter(`error_count{type="onError"}`)
	OnUpdateErrorCount   = metrics.NewCounter(`error_count{type="onUpdate"}`)
	RateLimitErrorCount  = metrics.NewCounter(`error_count{type="rateLimit"}`)
	TooManyRequestsCount = metrics.NewCounter(`error_count{type="tooManyRequests"}`)

	UnhandledCallbackCount = metrics.NewCounter(`error_count{type="unhandledCallback"}`)
	SlowUpdateCount        = metrics.NewCounter(`error_count{type="slowUpdate"}`)

	DisciplinesListActionRequestTotal  = metrics.NewCounter(`request_total{type="DisciplinesListAction"}`)
	DisciplineScoresActionRequestTotal = metrics.NewCounter(`request_total{type="DisciplineScoresAction"}`)

	// sendWaitingCount is the number of messages waiting for the send rate limiter (shared by replies and notifications)
	sendWaitingCount        atomic.Int64
	RateLimiterWaitingGauge = metrics.NewGauge(`rate_limiter_waiting`, func() float64 {
		return float64(sendWaitingCount.Load())
	})
)

func telegramApiErrorCounter(method string) *metrics.Counter {
	return metrics.GetOrCreateCounter(fmt.Sprintf(`error_count{type="telegramApi",method=%q}`, method))
}
