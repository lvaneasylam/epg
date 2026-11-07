package server

import (
	"sync"
)

// keyedFlight 按 key 互斥的请求合并锁：同 key 并发回源串行化，后到者
// 拿到锁后先复查缓存（leader 已回填则直接按命中返回），把同 key 惊群
// （如 20 个盒子同时请求同一频道）合并为一次数据库回源。
// 与通用 singleflight 共享结果的差异：这里不共享执行——leader 失败
// （超时/客户端断开）不连坐等待者，各自用自己的 ctx 回源重试，
// 语义与逐请求回源一致。
type keyedFlight struct {
	mu   sync.Mutex
	keys map[string]*keyLock
}

// keyLock 单 key 互斥锁 + 引用计数（含持锁者与全部等待者）。
type keyLock struct {
	mu   sync.Mutex
	refs int
}

// acquire 获取 key 的独占执行权（已有人持有时阻塞等待），
// 返回的 release 必须且只能调用一次（defer），末位释放者清理条目防泄漏。
func (f *keyedFlight) acquire(key string) func() {
	f.mu.Lock()
	if f.keys == nil { // 零值可用（Server 直接以字段形式持有）
		f.keys = make(map[string]*keyLock)
	}
	l, ok := f.keys[key]
	if !ok {
		l = &keyLock{}
		f.keys[key] = l
	}
	l.refs++ // 先记引用再等锁：等待者计入后 refs 不会提前归零
	f.mu.Unlock()

	l.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Unlock()
			f.mu.Lock()
			l.refs--
			if l.refs == 0 {
				delete(f.keys, key)
			}
			f.mu.Unlock()
		})
	}
}
