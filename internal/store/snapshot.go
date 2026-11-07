// 频道元数据快照：epg_channels 全量 + epg_bindings 在进程内的不可变缓存，
// 供读路径（FindChannel / timeline 回源）免去每请求的元数据 WAN 查询
// （此前未命中一次 = 绑定查询 + 全表读，20 并发即打满连接池）。
// 失效策略：写路径（同步/绑定变更）触发后台强制刷新，旧快照无缝续供
// ——用户请求永不等待重建（同步压库期间尤为关键，重建只影响数据
// 新鲜度不影响延迟）；周期过期同样走后台刷新兜底跨进程变更。
package store

import (
	"context"
	"strings"
	"time"
)

// snapshotTTL 快照有效期：周期刷新的触发周期，仅覆盖跨进程变更/直改库的
// 传播窗口（同进程写路径已即时触发强制刷新，不受此 TTL 限制）。频道/绑定
// 只在同步周期（默认 6h）内变化，取分钟级即可；过短会让周期性全表读
// 在慢链路（应用与库跨公网部署）上频繁挤占带宽，给并发请求拖长尾。
const snapshotTTL = 2 * time.Minute

// channelSnapshot 频道元数据不可变快照，构建后只读、并发共享。
type channelSnapshot struct {
	all      []Channel           // 全部频道行（与 AllChannels 同源，含非代表行）
	bindings BindingMap          // 绑定原始键视图（ChannelMetaSnapshot 用，保持 ApplyBindings 口径）
	byID     map[int64]*Channel  // id -> 行（绑定目标解析）
	byName   map[string]*Channel // 精确名 -> 最优行（isBetter 口径，键为原始大小写）
	byXmltv  map[string]*Channel // xmltv_id -> 最优行
	byKey    map[string]*Channel // search_key -> 最优行（宽松匹配）
	byLower  map[string]int64    // strings.ToLower(绑定名) -> 目标 id（请求路径查找键）
	loadedAt time.Time
}

// newChannelSnapshot 纯函数：由频道全量与绑定 map 构建索引，单测入口。
// 同键多候选（跨源同名/同 xmltv_id/同搜索键）统一按 isBetter 取最优。
func newChannelSnapshot(all []Channel, bindings BindingMap) *channelSnapshot {
	snap := &channelSnapshot{
		all:      all,
		bindings: bindings,
		byID:     make(map[int64]*Channel, len(all)),
		byName:   make(map[string]*Channel, len(all)),
		byXmltv:  make(map[string]*Channel, len(all)),
		byKey:    make(map[string]*Channel, len(all)),
		byLower:  make(map[string]int64, len(bindings)),
	}
	best := func(m map[string]*Channel, key string, c *Channel) {
		if key == "" {
			return
		}
		if cur, ok := m[key]; !ok || isBetter(c, cur) {
			m[key] = c
		}
	}
	for i := range all {
		c := &all[i]
		snap.byID[c.ID] = c
		best(snap.byName, c.Name, c)
		best(snap.byXmltv, c.XmltvID, c)
		best(snap.byKey, c.SearchKey, c)
	}
	for name, id := range bindings {
		snap.byLower[strings.ToLower(name)] = id
	}
	return snap
}

// findInSnapshot 纯函数：按请求路径的查找顺序解析频道——
// 手动绑定（小写键，保持表 collation utf8mb4_general_ci 的大小写不敏感语义）
// → 精确名 → xmltv_id → 宽松（search_key）。
// 绑定目标行已被同步清理（悬空绑定）时回退名字匹配，与此前 JOIN 查不到
// 即继续走名字匹配的行为一致。返回指向快照内部的指针，调用方负责值拷贝。
func findInSnapshot(snap *channelSnapshot, name string) *Channel {
	if id, ok := snap.byLower[strings.ToLower(name)]; ok {
		if c, ok2 := snap.byID[id]; ok2 {
			return c
		}
	}
	if c, ok := snap.byName[name]; ok {
		return c
	}
	if c, ok := snap.byXmltv[name]; ok {
		return c
	}
	if key := SearchKey(name); key != "" {
		if c, ok := snap.byKey[key]; ok {
			return c
		}
	}
	return nil
}

// channelSnapshot 读取快照：TTL 内直接复用；过期但有旧快照时立即返回旧
// 快照并触发后台刷新（请求零等待）；仅冷启动（无任何快照）同步构建。
func (s *Store) channelSnapshot(ctx context.Context) (*channelSnapshot, error) {
	if snap := s.snap.Load(); snap != nil {
		if time.Since(snap.loadedAt) < snapshotTTL {
			return snap, nil
		}
		s.refreshSnapshot(false) // 周期过期：非强制（新鲜则跳过）
		return snap, nil
	}
	return s.buildSnapshot(ctx, true)
}

// buildSnapshot 互斥重建快照。skipFresh 且现快照未过期时直接复用
// （冷启动惊群合并/周期刷新去重）；重建失败时若有旧快照则降级返回旧
// 数据（可用性优先：旧元数据好过报错），无旧快照才返回错误。
func (s *Store) buildSnapshot(ctx context.Context, skipFresh bool) (*channelSnapshot, error) {
	s.snapMu.Lock()
	defer s.snapMu.Unlock()
	if skipFresh {
		if snap := s.snap.Load(); snap != nil && time.Since(snap.loadedAt) < snapshotTTL {
			return snap, nil // 等锁/并发期间别人已重建
		}
	}
	all, err := s.AllChannels(ctx)
	if err != nil {
		return s.fallbackSnapshot(err)
	}
	bindings, err := s.BindingChannelMap(ctx)
	if err != nil {
		return s.fallbackSnapshot(err)
	}
	snap := newChannelSnapshot(all, bindings)
	s.snap.Store(snap)
	return snap, nil
}

func (s *Store) fallbackSnapshot(err error) (*channelSnapshot, error) {
	if snap := s.snap.Load(); snap != nil {
		return snap, nil
	}
	return nil, err
}

// refreshSnapshot 后台单飞刷新：refreshing 标记合并并发的触发（同步期间
// 连续失效收敛为一次重建），失败静默（下次过期重试）。
// force=true 跳过新鲜检查强制重建（写路径失效用，绑定变更尽快可见）；
// 单飞期间到达的强制刷新不丢失——记入 pendingForce，由当前轮结束后
// 补跑（否则连续写路径变更只有第一次可见，其余要等 TTL 兜底）。
func (s *Store) refreshSnapshot(force bool) {
	if force {
		s.pendingForce.Store(true)
	}
	if !s.refreshing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		defer s.refreshing.Store(false)
		for {
			force := s.pendingForce.Swap(false)
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			_, _ = s.buildSnapshot(ctx, !force)
			cancel()
			if !s.pendingForce.Load() {
				return // 收敛：刷新期间无新的强制失效
			}
		}
	}()
}

// invalidateSnapshot 写路径自失效（同步写入/绑定变更后调用）：
// 旧快照继续无缝供给，后台强制刷新；跨进程变更由 snapshotTTL 兜底。
func (s *Store) invalidateSnapshot() { s.refreshSnapshot(true) }

// ChannelMetaSnapshot 返回快照视图（频道全量 + 绑定原始键 map），供低频
// 回源路径（timeline miss 重建）复用，替代 AllChannels+BindingChannelMap
// 两条直查。返回切片与 map 共享只读：调用方不得修改元素
// （ApplyBindings/FilterHidden 均产新切片，现状调用安全）。
func (s *Store) ChannelMetaSnapshot(ctx context.Context) ([]Channel, BindingMap, error) {
	snap, err := s.channelSnapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	return snap.all, snap.bindings, nil
}
