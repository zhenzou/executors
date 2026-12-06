package executors

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/aptible/supercronic/cronexpr"

	"github.com/zhenzou/executors/cron"
	"github.com/zhenzou/executors/internal/timer"
	"github.com/zhenzou/executors/routine"
)

func NewPoolScheduleExecutor(opts ..._PoolExecutorOption) ScheduledExecutor {
	executor := internalNewPoolExecutorService[any](opts...)
	scheduleExecutor := PoolScheduleExecutor{
		PoolExecutor: executor,
		dispatcher:   cron.NewDispatcher[Runnable](executor.opts.Logger),
	}
	return &scheduleExecutor
}

type PoolScheduleExecutor struct {
	*PoolExecutor[any]
	mu               sync.Mutex
	closed           bool
	tw               *timer.TimerWheel
	cronScheduleOnce sync.Once
	dispatcher       cron.Dispatcher[Runnable]
}

func (p *PoolScheduleExecutor) Schedule(r Runnable, delay time.Duration) (CancelFunc, error) {
	p.opts.Logger.Debug("start to schedule new task", slog.Duration("delay", delay))

	return p.schedule(r, delay, 0)
}

func (p *PoolScheduleExecutor) ScheduleFunc(fn func(ctx context.Context), delay time.Duration) (CancelFunc, error) {
	return p.Schedule(RunnableFunc(fn), delay)
}

func (p *PoolScheduleExecutor) ScheduleAtFixRate(r Runnable, period time.Duration) (CancelFunc, error) {
	if period <= 0 {
		return nil, ErrInvalidPeriod
	}
	p.opts.Logger.Debug("start to schedule new task at fix rate", slog.Duration("period", period))
	return p.schedule(r, period, period)
}

func (p *PoolScheduleExecutor) schedule(r Runnable, delay, period time.Duration) (CancelFunc, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrShutdown
	}
	if p.tw == nil {
		p.tw = timer.NewTimerWheel(p.opts.Logger)
	}

	return p.tw.Schedule(delay, period, func() {
		err := p.PoolExecutor.Execute(r)
		if err != nil && !errors.Is(err, ErrShutdown) {
			p.opts.ErrorHandler.CatchError(r, err)
		}
	})
}

func (p *PoolScheduleExecutor) ScheduleFuncAtFixRate(fn func(ctx context.Context), delay time.Duration) (CancelFunc, error) {
	return p.ScheduleAtFixRate(RunnableFunc(fn), delay)
}

func (p *PoolScheduleExecutor) ScheduleAtCronRate(r Runnable, rule CRONRule) (CancelFunc, error) {
	expr, err := cronexpr.ParseStrict(rule.Expr)
	if err != nil {
		return nil, ErrInvalidCronExpr
	}
	location, err := time.LoadLocation(rule.Timezone)
	if err != nil {
		return nil, ErrInvalidCronTimezone
	}

	p.opts.Logger.Debug("start to schedule new task at cron rate", slog.Any("rule", rule))

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrShutdown
	}

	removeFunc := p.dispatcher.AddTask(r, expr, location)

	p.cronScheduleOnce.Do(p.dispatchCRON)

	return removeFunc, nil
}

func (p *PoolScheduleExecutor) ScheduleFuncAtCronRate(fn func(ctx context.Context), rule CRONRule) (CancelFunc, error) {
	return p.ScheduleAtCronRate(RunnableFunc(fn), rule)
}

func (p *PoolScheduleExecutor) dispatchCRON() {
	routine.GoWithRecovery(p.opts.Logger, func() {
		p.opts.Logger.Debug("start to dispatch cron tasks")
		ch := p.dispatcher.GetReadyTask()
		for r := range ch {
			p.opts.Logger.Debug("start to execute cron task")

			err := p.Execute(r)
			if err != nil {
				if errors.Is(err, ErrShutdown) {
					return
				}
				p.opts.Logger.Debug("fail to execute cron task")

				p.opts.ErrorHandler.CatchError(r, err)
			}
		}
	}, p.dispatchCRON)
}

func (p *PoolScheduleExecutor) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		p.dispatcher.Shutdown()
		if p.tw != nil {
			p.tw.Stop()
		}
	}
	p.mu.Unlock()

	return p.PoolExecutor.Shutdown(ctx)
}
