/*
 * Licensed to the Apache Software Foundation (ASF) under one or more
 * contributor license agreements.  See the NOTICE file distributed with
 * this work for additional information regarding copyright ownership.
 * The ASF licenses this file to You under the Apache License, Version 2.0
 * (the "License"); you may not use this file except in compliance with
 * the License.  You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

// Package timer contains the timer wheel adapted from github.com/dubbogo/timer v0.1.0.
// The fork uses standard library synchronization and retains the callback scheduling API needed by executors.
package timer

import (
	"container/list"
	"errors"
	"log/slog"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

var ErrClosed = errors.New("timer wheel closed")

const tickInterval = 10 * time.Millisecond

var slotIntervals = [...]time.Duration{time.Second, time.Minute, time.Hour, 24 * time.Hour}

type timerNode struct {
	trigger     time.Duration
	period      time.Duration
	callback    func()
	slot        *list.List
	element     *list.Element
	stopped     atomic.Bool
	dispatching atomic.Bool
}

type timerAction struct {
	node   *timerNode
	remove bool
}

// TimerWheel places future callbacks into sorted time slots and moves them
// toward the shortest slot as their trigger times approach.
type TimerWheel struct {
	start   time.Time
	clock   time.Duration
	slots   [len(slotIntervals) + 1]list.List
	actions chan timerAction
	stop    chan struct{}
	once    sync.Once
	logger  *slog.Logger
}

func NewTimerWheel(logger *slog.Logger) *TimerWheel {
	wheel := &TimerWheel{
		start:   time.Now(),
		actions: make(chan timerAction),
		stop:    make(chan struct{}),
		logger:  logger,
	}
	go wheel.loop()
	return wheel
}

// Schedule runs callback after delay. A positive period repeats the callback
// on the original schedule. The wheel coalesces periods shorter than its 10 ms
// resolution and skips ticks while a previous callback is being dispatched.
func (w *TimerWheel) Schedule(delay, period time.Duration, callback func()) (func(), error) {
	node := &timerNode{
		trigger:  time.Since(w.start) + delay,
		period:   period,
		callback: callback,
	}
	select {
	case <-w.stop:
		return nil, ErrClosed
	case w.actions <- timerAction{node: node}:
	}
	return func() {
		if !node.stopped.CompareAndSwap(false, true) {
			return
		}
		select {
		case <-w.stop:
		case w.actions <- timerAction{node: node, remove: true}:
		}
	}, nil
}

func (w *TimerWheel) Stop() {
	w.once.Do(func() { close(w.stop) })
}

func (w *TimerWheel) loop() {
	ticker := time.NewTicker(tickInterval)
	defer ticker.Stop()
	defer func() {
		for i := range w.slots {
			for front := w.slots[i].Front(); front != nil; front = w.slots[i].Front() {
				front.Value.(*timerNode).remove()
			}
		}
	}()
	for {
		select {
		case <-w.stop:
			return
		default:
		}
		select {
		case <-w.stop:
			return
		case action := <-w.actions:
			if action.remove {
				action.node.remove()
			} else {
				w.insert(action.node)
			}
		case <-ticker.C:
			w.advance(time.Since(w.start))
		}
	}
}

func (w *TimerWheel) advance(now time.Duration) {
	previous := w.clock
	w.clock = now
	for level := len(slotIntervals); level > 0; level-- {
		interval := slotIntervals[level-1]
		if previous/interval != now/interval {
			w.cascade(level, interval)
		}
	}
	for front := w.slots[0].Front(); front != nil; front = w.slots[0].Front() {
		node := front.Value.(*timerNode)
		if node.trigger > now {
			break
		}
		node.remove()
		if node.stopped.Load() {
			continue
		}
		w.dispatch(node)
		if node.period > 0 {
			// Keep the original phase without replaying missed ticks.
			node.trigger = now + (node.period - (now-node.trigger)%node.period)
			w.insert(node)
		}
	}
}

func (w *TimerWheel) dispatch(node *timerNode) {
	if !node.dispatching.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer node.dispatching.Store(false)
		defer func() {
			if cause := recover(); cause != nil {
				w.logger.Error("timer callback panicked", slog.Any("cause", cause), slog.String("stack", string(debug.Stack())))
			}
		}()
		select {
		case <-w.stop:
			return
		default:
		}
		if !node.stopped.Load() {
			node.callback()
		}
	}()
}

func (w *TimerWheel) cascade(level int, interval time.Duration) {
	slot := &w.slots[level]
	for front := slot.Front(); front != nil; front = slot.Front() {
		node := front.Value.(*timerNode)
		if node.trigger-w.clock >= interval {
			break
		}
		node.remove()
		w.insert(node)
	}
}

// insert scans only the chosen slot and is linear in that slot's size in the worst case.
func (w *TimerWheel) insert(node *timerNode) {
	level := 0
	distance := node.trigger - w.clock
	for level < len(slotIntervals) && distance >= slotIntervals[level] {
		level++
	}
	slot := &w.slots[level]
	node.slot = slot
	for element := slot.Back(); element != nil; element = element.Prev() {
		if other := element.Value.(*timerNode); other.trigger <= node.trigger {
			node.element = slot.InsertAfter(node, element)
			return
		}
	}
	node.element = slot.PushFront(node)
}

func (node *timerNode) remove() {
	if node.element != nil {
		node.slot.Remove(node.element)
		node.slot, node.element = nil, nil
	}
}
