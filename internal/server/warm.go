package server

// /api/epg 响应热缓存预热：昨/今/明三天全部对外频道的 DIYP 响应在
// 同步完成后主动写入缓存（对齐 XML"更新时顺便生成"的模式），
// 播放器请求直达缓存，不再回源数据库。

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"goepg/internal/cache"
	"goepg/internal/epgtime"
	"goepg/internal/store"
)

// tryWarmEPG 尝试触发预热（异步执行，几十秒不阻塞调用方）：
// 已有预热在进行中时返回 false。手动触发（admin）与自动调度共用此入口。
func (s *Server) tryWarmEPG() bool {
	if !s.warmMu.TryLock() {
		return false
	}
	go func() {
		defer s.warmMu.Unlock()
		s.warmEPGCache()
	}()
	return true
}

const (
	// epgWarmTTL 热缓存有效期：只需覆盖同步周期（默认 6h）与跨天滚动窗口，
	// 每次预热都会覆盖刷新。
	epgWarmTTL = 48 * time.Hour
	// warmAfterChange 数据版本变化（同步完成/绑定变更）后延迟预热：
	// 错开同步收尾的数据库负载。
	warmAfterChange = 5 * time.Minute
	// warmDailyClock 每日固定预热时刻（业务时区）：跨天后昨/今/明窗口滚动。
	warmDailyClock = 5 * time.Minute
)

// watchEPGWarm 预热调度，每分钟检查一次，触发点二选一命中即预热：
//   - 数据版本变化后 5 分钟（启动视为一次变化，即启动 +5min 先热一次；
//     连续变化重新计时，跟随最后一次更新）
//   - 每天 00:05（业务时区），跨天滚动热窗口
//
// 单 goroutine 串行执行，天然避免并发预热。
func (s *Server) watchEPGWarm() {
	lastVer := s.dataVersion()
	verChangedAt := time.Now()                             // 启动视为一次版本变化
	lastWarmedVer := ""                                    // 已据此版本完成预热的版本号
	lastDaily := epgtime.FormatDate(time.Now().In(s.tz())) // 启动日已完成（若 00:05 已过，由启动 +5min 预热覆盖；跨天后自然触发）
	for {
		now := time.Now().In(s.tz())
		if ver := s.dataVersion(); ver != lastVer {
			lastVer, verChangedAt = ver, time.Now()
		}
		due := false
		if lastVer != lastWarmedVer && time.Since(verChangedAt) >= warmAfterChange {
			lastWarmedVer = lastVer
			due = true
		}
		if today := epgtime.FormatDate(now); lastDaily != today &&
			now.After(epgtime.DayStart(now, s.tz()).Add(warmDailyClock)) {
			lastDaily = today
			due = true
		}
		if due {
			s.tryWarmEPG()
		}
		time.Sleep(time.Minute)
	}
}

// warmEntry 一条待预写的 /api/epg 缓存条目：chName 为对外查询名（缓存键
// 与 channel_name 回显值），channelID 为节目来源行（绑定别名指向目标行）。
type warmEntry struct {
	chName    string
	channelID int64
}

// warmEntries 纯函数：预热键集合 = 代表频道 + 全部有效绑定的对外名。
// 纯别名（绑定名不在库内，如 CCTV-2→CCTV2）与绑定名≠代表名的绑定由此
// 进预热——此前它们永不预热，别名流量永远走回源路径。
// 悬空绑定（目标行已被同步清理）跳过：预热不得把空节目单钉进长效缓存，
// 请求路径对悬空绑定回退名字匹配（行为一致）。
// 同名绑定（绑定名=代表名）的键由代表条目产出（ApplyBindings 已把代表
// 替换为绑定目标），按名去重不重复产出。
func warmEntries(channels []store.Channel, bindings store.BindingMap,
	byID map[int64]store.Channel) []warmEntry {
	seen := make(map[string]bool, len(channels)+len(bindings))
	out := make([]warmEntry, 0, len(channels)+len(bindings))
	for _, c := range channels {
		seen[c.Name] = true
		out = append(out, warmEntry{chName: c.Name, channelID: c.ID})
	}
	for name, id := range bindings {
		if seen[name] {
			continue
		}
		if _, ok := byID[id]; !ok {
			continue // 悬空绑定
		}
		out = append(out, warmEntry{chName: name, channelID: id})
	}
	return out
}

// warmEPGCache 预热昨/今/明三天全部对外频道（含绑定别名）的 /api/epg 响应。
// 逐天处理控制内存峰值；空节目频道也写缓存（值为合法空结构），
// 避免无节目频道每次请求都回源。
func (s *Server) warmEPGCache() {
	if s.cfg.Icon.BaseURL == "" {
		log.Printf("[warm] 未配置 icon.base_url，epg 热缓存预热跳过" +
			"（icon 地址依赖请求 Host 动态生成，无法预生成稳定地址）")
		return
	}
	ctx := context.Background()
	all, err := s.store.AllChannels(ctx)
	if err != nil {
		log.Printf("[warm] 预热失败（频道查询）: %v", err)
		return
	}
	bindings, err := s.store.BindingChannelMap(ctx)
	if err != nil {
		log.Printf("[warm] 预热失败（绑定查询）: %v", err)
		return
	}
	channels := store.ApplyBindings(all, bindings) // 对外代表频道，与 /api/epg 查找口径一致

	byID := make(map[int64]store.Channel, len(all))
	for _, c := range all {
		byID[c.ID] = c
	}
	entries := warmEntries(channels, bindings, byID)

	// 节目查询 id 集合：代表频道 ∪ 绑定目标（目标可能是非代表行，
	// 只查代表会漏掉绑定目标行的节目）
	idSet := make(map[int64]bool, len(entries))
	for _, e := range entries {
		idSet[e.channelID] = true
	}
	ids := make([]int64, 0, len(idSet))
	for id := range idSet {
		ids = append(ids, id)
	}

	start := time.Now()
	total := 0
	today := epgtime.DayStart(time.Now(), s.tz())
	for off := -1; off <= 1; off++ {
		day := today.AddDate(0, 0, off)
		dateStr := epgtime.FormatDate(day)

		progs, err := s.store.ProgrammesBetween(ctx, ids, day, day.Add(24*time.Hour), true)
		if err != nil {
			log.Printf("[warm] 预热失败（%s 节目查询）: %v", dateStr, err)
			return
		}
		byChannel := make(map[int64][]store.Programme, len(ids))
		for _, p := range progs {
			byChannel[p.ChannelID] = append(byChannel[p.ChannelID], p)
		}

		kvs := make([]cache.KV, 0, len(entries))
		for _, e := range entries {
			body := buildEPGBody(e.chName, dateStr, iconJoin(s.cfg.Icon.BaseURL, e.chName),
				byChannel[e.channelID], day, s.tz())
			kvs = append(kvs, cache.KV{Key: epgCacheKey(e.chName, dateStr), Val: body})
		}
		s.cache.MSet(ctx, kvs, epgWarmTTL)
		total += len(kvs)
	}
	log.Printf("[warm] epg 热缓存预热完成: %d 对外名（含 %d 绑定别名）× 3 天 = %d 键, 耗时 %s",
		len(entries), len(entries)-len(channels), total, time.Since(start).Round(time.Millisecond))

	s.warmTimeline(ctx, all, bindings, today)
}

// warmTimeline 预热当天 timeline 分片缓存（首页时间轴，只预热今天：
// 历史/明天按需回填即可）。分片 gzip 存储，命中时逐片拉取渐进输出。
func (s *Server) warmTimeline(ctx context.Context, all []store.Channel, bindings store.BindingMap, today time.Time) {
	hidden, err := s.store.HiddenSet(ctx)
	if err != nil {
		log.Printf("[warm] timeline 预热失败（隐藏名单查询）: %v", err)
		return
	}
	channels := store.FilterHidden(store.ApplyBindings(all, bindings), hidden)
	dateStr := epgtime.FormatDate(today)

	meta, _ := json.Marshal(timelineMeta{Date: dateStr, DayStart: today.Format(time.RFC3339)})
	var shards [][]byte
	n, err := s.forEachTimelineShard(ctx, today, channels, s.cfg.Icon.BaseURL,
		func(i int, shard []byte) error {
			if i == 0 {
				shard = append(append(meta, '\n'), shard...)
			}
			shards = append(shards, gzipBytes(shard))
			return nil
		})
	if err != nil {
		log.Printf("[warm] timeline 预热失败: %v", err)
		return
	}
	idxRaw, _ := json.Marshal(timelineIdx{timelineMeta{Date: dateStr, DayStart: today.Format(time.RFC3339)}, n})
	s.cache.Set(ctx, timelineIdxKey(dateStr), idxRaw, epgWarmTTL)
	for i, sh := range shards {
		s.cache.Set(ctx, timelineShardKey(dateStr, i), sh, epgWarmTTL)
	}
	total := 0
	for _, sh := range shards {
		total += len(sh)
	}
	log.Printf("[warm] timeline 热缓存预热完成: %d 频道, %d 片, %d 字节(压缩后)",
		len(channels), n, total)
}
