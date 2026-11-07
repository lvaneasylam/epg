package server

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestKeyedFlightSerializesSameKey(t *testing.T) {
	var f keyedFlight
	var inFlight, max atomic.Int32
	var done sync.WaitGroup
	const n = 20
	done.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer done.Done()
			release := f.acquire("same")
			defer release()
			cur := inFlight.Add(1)
			for {
				old := max.Load()
				if cur <= old || max.CompareAndSwap(old, cur) {
					break
				}
			}
			// 模拟回源耗时，放大竞争窗口
			for j := 0; j < 1000; j++ {
			}
			inFlight.Add(-1)
		}()
	}
	done.Wait()
	if max.Load() != 1 {
		t.Errorf("同 key 应严格串行（临界区并发=1），实测最大并发 %d", max.Load())
	}
}

func TestKeyedFlightParallelDifferentKeys(t *testing.T) {
	var f keyedFlight
	// 两个 key 同时持锁后向对方发信号，验证可并行（死锁则超时失败）
	release1 := f.acquire("k1")
	defer release1()
	release2 := f.acquire("k2")
	defer release2()
	entered := make(chan struct{})
	go func() {
		r := f.acquire("k1") // 等待 k1 释放，验证同 key 仍互斥
		r()
		close(entered)
	}()
	select {
	case <-entered:
		t.Fatal("k1 未释放前，同 key 不应进入")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestKeyedFlightCleanupAndReuse(t *testing.T) {
	var f keyedFlight
	for i := 0; i < 100; i++ {
		release := f.acquire("k")
		release()
	}
	f.mu.Lock()
	n := len(f.keys)
	f.mu.Unlock()
	if n != 0 {
		t.Errorf("全部 release 后条目应清理，残留 %d", n)
	}
	// 清理后可重新获取
	release := f.acquire("k")
	release()
}
