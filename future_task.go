package executors

import (
	"context"
	"fmt"
	"sync"
)

type ErrInvalidState struct {
	state uint32
}

func (e ErrInvalidState) Error() string {
	switch e.state {
	case _StateNew:
		return "state:new"
	case _StateCompleting:
		return "state:completing"
	case _StateNormal:
		return "state:normal"
	case _StateCanceled:
		return "state:canceled"
	case _StateError:
		return "state:error"
	case _StateRunning:
		return "state:running"
	default:
		return fmt.Sprintf("unknown state %d", e.state)
	}
}

const (
	_StateNew uint32 = iota
	_StateCompleting
	_StateNormal
	_StateCanceled
	_StateError
	_StateRunning
)

type FutureTask[T any] struct {
	mu          sync.Mutex
	val         T
	err         error
	callable    Callable[T]
	closeCh     chan struct{}
	state       uint32
	cancelFunc  context.CancelFunc
	thenFunc    ThenFunction[T]
	catchFunc   CatchFunction
	thenCalled  bool
	catchCalled bool
	thenErr     error
}

func NewFutureTask[T any](callable Callable[T]) *FutureTask[T] {
	return &FutureTask[T]{
		callable: callable,
		closeCh:  make(chan struct{}),
	}
}

// Run implement runnable
func (f *FutureTask[T]) Run(ctx context.Context) {
	f.mu.Lock()
	if f.state != _StateNew {
		f.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	f.cancelFunc = cancel
	f.state = _StateRunning
	f.mu.Unlock()
	defer cancel()
	defer func() {
		if cause := recover(); cause != nil {
			f.completeError(ErrPanic{Cause: cause})
			panic(cause)
		}
	}()

	val, err := f.callable.Call(ctx)
	if err != nil {
		f.completeError(err)
		return
	}
	f.complete(val, nil, _StateNormal)
}

// Get waits for the task result until ctx is done. Use Cancel to cancel the task.
func (f *FutureTask[T]) Get(ctx context.Context) (T, error) {
	if f.Completed() {
		return f.val, f.err
	}
	select {
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	case <-f.closeCh:
		return f.val, f.err
	}
}

func (f *FutureTask[T]) Then(thenFunc ThenFunction[T]) NotThenableFuture[T] {
	f.mu.Lock()
	f.thenFunc = thenFunc
	f.mu.Unlock()
	f.postComplete()
	return f
}

func (f *FutureTask[T]) Catch(catchFunc CatchFunction) NotChainableFuture[T] {
	f.mu.Lock()
	f.catchFunc = catchFunc
	f.mu.Unlock()
	f.postComplete()
	return f
}

func (f *FutureTask[T]) completeError(err error) {
	var zero T
	f.complete(zero, err, _StateError)
}

func (f *FutureTask[T]) complete(val T, err error, state uint32) bool {
	f.mu.Lock()
	if f.state != _StateNew && f.state != _StateRunning {
		f.mu.Unlock()
		return false
	}
	f.val, f.err, f.state = val, err, state
	cancel := f.cancelFunc
	close(f.closeCh)
	f.mu.Unlock()
	if state == _StateCanceled && cancel != nil {
		cancel()
	}
	f.postComplete()
	return true
}

func (f *FutureTask[T]) postComplete() {
	f.mu.Lock()
	callbackErr := f.err
	if f.state == _StateNormal {
		if f.thenFunc != nil && !f.thenCalled {
			then, val := f.thenFunc, f.val
			f.thenCalled = true
			f.mu.Unlock()
			err := then(val)
			f.mu.Lock()
			f.thenErr = err
		}
		callbackErr = f.thenErr
	}
	if callbackErr == nil || f.catchFunc == nil || f.catchCalled {
		f.mu.Unlock()
		return
	}
	catch := f.catchFunc
	f.catchCalled = true
	f.mu.Unlock()
	catch(callbackErr)
}

func (f *FutureTask[T]) Cancel() bool {
	var zero T
	return f.complete(zero, ErrFutureCanceled, _StateCanceled)
}

func (f *FutureTask[T]) Canceled() bool {
	return f.Completed() && f.state == _StateCanceled
}

func (f *FutureTask[T]) Completed() bool {
	select {
	case <-f.closeCh:
		return true
	default:
		return false
	}
}

func (f *FutureTask[T]) CompletedError() bool {
	return f.Completed() && f.err != nil
}
