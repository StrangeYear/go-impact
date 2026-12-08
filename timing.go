package main

import (
	"fmt"
	"os"
	"time"
)

// phaseTimer 在 --timing 打开时把各分析阶段耗时写到 stderr，用于定位一次分析慢在哪一步；关闭时不产生任何输出。
type phaseTimer struct {
	enabled bool
	start   time.Time
	last    time.Time
}

var timing = &phaseTimer{}

func (t *phaseTimer) enable() {
	now := time.Now()
	t.enabled = true
	t.start = now
	t.last = now
}

// mark 记录自上一个阶段结束以来的耗时与累计耗时。
func (t *phaseTimer) mark(phase string) {
	if !t.enabled {
		return
	}
	now := time.Now()
	_, _ = fmt.Fprintf(os.Stderr, "[timing] %-28s %8.2fs (total %.2fs)\n", phase, now.Sub(t.last).Seconds(), now.Sub(t.start).Seconds())
	t.last = now
}
