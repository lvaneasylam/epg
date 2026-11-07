package store

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
)

// DeleteSourceData 删除某源的全部频道与节目（源被移除时调用；常规同步
// 已改为 UPSERT + 差量清理，不再全删，历史节目得以保留）。
func (s *Store) DeleteSourceData(ctx context.Context, source string) error {
	if _, err := s.db.ExecContext(ctx,
		`DELETE p FROM epg_programmes p
		 JOIN epg_channels c ON p.channel_id = c.id
		 WHERE c.source = ?`, source); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM epg_channels WHERE source = ?`, source)
	if err == nil {
		s.invalidateSnapshot() // 频道集合已变，快照即时失效
	}
	return err
}

// ChannelInput 待写入的频道（同步阶段产物）。
type ChannelInput struct {
	XmltvID string
	Name    string
	Icon    string
}

// sourceChannelRow 同步写回读的源频道行（差量清理与新增频道登记用）。
type sourceChannelRow struct {
	id   int64
	xid  string
	name string
}

// ReplaceSourceChannels 同步某源频道：UPSERT（id 稳定，历史节目才挂得住）+
// 差量清理源里已消失的频道（连同其节目）。
// hideNew 时把对外名全库首现的频道自动登记进隐藏表（新增频道不上首页，
// 管理页勾选放行；空库首次导入豁免，保证新部署首页有内容）。
// 返回 xmltv_id -> 频道 id 映射，供节目写入阶段关联。
// 源文件内同一 xmltv_id 重复出现时仅保留第一个（真实源数据存在此脏数据，撞 uk 需去重）。
func (s *Store) ReplaceSourceChannels(ctx context.Context, source string, priority int,
	channels []ChannelInput, hideNew bool) (map[string]int64, error) {
	deduped := make([]ChannelInput, 0, len(channels))
	seen := make(map[string]bool, len(channels))
	for _, c := range channels {
		// MySQL utf8mb4 默认排序规则不区分大小写：tvN 与 Tvn 会撞唯一键，
		// 去重键必须同样按小写归一化
		key := strings.ToLower(c.XmltvID)
		if seen[key] {
			continue
		}
		seen[key] = true
		deduped = append(deduped, c)
	}
	channels = deduped

	// 写前"已知名"集合 = 库内全部对外名 ∪ 隐藏表已登记名（跨源，判断
	// "名字首现"用），放在 UPSERT 前拍快照。并入隐藏表是因为零节目频道
	// 会被同步收尾清理、下轮源里带节目又回来——不并入的话每轮都被当
	// "新频道"重复登记（日志误报）；并入后回归频道视为已知，登记语义
	// 不变（隐藏表本就有其记录）。
	var knownNames map[string]bool
	if hideNew {
		knownNames = make(map[string]bool)
		rows, err := s.db.QueryContext(ctx,
			`SELECT name FROM epg_channels UNION SELECT channel_name FROM epg_hidden_channels`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var n string
			if err := rows.Scan(&n); err != nil {
				rows.Close()
				return nil, err
			}
			knownNames[strings.ToLower(n)] = true // 小写归一：对齐表 collation 大小写不敏感语义
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}

	// 已有频道行 UPSERT：更新 name/icon/priority/updated_at，id 不变
	now := time.Now()
	const batch = 500
	var sb strings.Builder
	for start := 0; start < len(channels); start += batch {
		end := min(start+batch, len(channels))
		sb.Reset()
		sb.WriteString(`INSERT INTO epg_channels (source, priority, xmltv_id, name, search_key, icon, updated_at) VALUES `)
		args := make([]any, 0, (end-start)*7)
		for i, c := range channels[start:end] {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?,?,?)")
			args = append(args, source, priority, c.XmltvID, c.Name, SearchKey(c.Name), c.Icon, now)
		}
		sb.WriteString(` ON DUPLICATE KEY UPDATE
			priority=VALUES(priority), name=VALUES(name), search_key=VALUES(search_key),
			icon=VALUES(icon), updated_at=VALUES(updated_at)`)
		if _, err := s.db.ExecContext(ctx, sb.String(), args...); err != nil {
			return nil, fmt.Errorf("写入源 %s 频道失败: %w", source, err)
		}
	}

	// 读回该源全部频道行，建映射并找出源里已消失的（连同节目删除）
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, xmltv_id, name FROM epg_channels WHERE source = ?`, source)
	if err != nil {
		return nil, err
	}
	var existing []sourceChannelRow
	for rows.Next() {
		var e sourceChannelRow
		if err := rows.Scan(&e.id, &e.xid, &e.name); err != nil {
			rows.Close()
			return nil, err
		}
		existing = append(existing, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	m := make(map[string]int64, len(existing))
	var vanishedIDs []int64
	for _, e := range existing {
		key := strings.ToLower(e.xid) // 键小写归一化，与去重口径一致
		if seen[key] {
			m[key] = e.id
		} else {
			vanishedIDs = append(vanishedIDs, e.id)
		}
	}
	if err := s.DeleteChannels(ctx, vanishedIDs); err != nil {
		return nil, fmt.Errorf("清理源 %s 消失频道失败: %w", source, err)
	}

	// 新增频道自动登记隐藏（旧行未改名的名字在 knownNames 中，天然排除；
	// 用户此前手动隐藏/放行的同名设置由 INSERT IGNORE 保留）
	if hideNew && len(knownNames) > 0 {
		if names := newHiddenNames(knownNames, existing); len(names) > 0 {
			if err := s.hideChannels(ctx, names); err != nil {
				return nil, fmt.Errorf("登记源 %s 新增频道隐藏失败: %w", source, err)
			}
			log.Printf("[store] 源 %s 新增频道 %d 个已自动隐藏（hide_new_channels，管理页勾选放行）",
				source, len(names))
		}
	}
	s.invalidateSnapshot() // 频道名/icon 可能已变，快照即时失效
	return m, nil
}

// newHiddenNames 纯函数：写后该源各行中，对外名不在写前已知名集合（库内
// ∪ 隐藏表，均小写归一）的视为"未经放行的新名字"（含旧行改名）；跨源
// 同名（已展示过）不登记；结果去重（保留原大小写，主键 CI 语义下同存）。
// 空库首次导入的豁免由调用方判断。
func newHiddenNames(known map[string]bool, rows []sourceChannelRow) []string {
	emitted := make(map[string]bool, len(rows))
	var out []string
	for _, r := range rows {
		key := strings.ToLower(r.name)
		if known[key] || emitted[key] {
			continue
		}
		emitted[key] = true
		out = append(out, r.name)
	}
	return out
}

// hideChannels 批量登记频道隐藏。INSERT IGNORE：同名已存在（用户此前
// 设置过）保留原设置不动。
func (s *Store) hideChannels(ctx context.Context, names []string) error {
	const batch = 500
	now := time.Now()
	for start := 0; start < len(names); start += batch {
		end := min(start+batch, len(names))
		var sb strings.Builder
		sb.WriteString(`INSERT IGNORE INTO epg_hidden_channels (channel_name, created_at) VALUES `)
		args := make([]any, 0, (end-start)*2)
		for i, n := range names[start:end] {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?)")
			args = append(args, n, now)
		}
		if _, err := s.db.ExecContext(ctx, sb.String(), args...); err != nil {
			return err
		}
	}
	return nil
}

// DeleteChannels 删除频道行及其全部节目（id 分批）。除源内消失频道的
// 差量清理外，也供同步层删除零节目频道。
func (s *Store) DeleteChannels(ctx context.Context, ids []int64) error {
	const batch = 500
	for start := 0; start < len(ids); start += batch {
		end := min(start+batch, len(ids))
		part := ids[start:end]
		args := make([]any, 0, len(part))
		ph := ""
		for i, id := range part {
			if i > 0 {
				ph += ","
			}
			ph += "?"
			args = append(args, id)
		}
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM epg_programmes WHERE channel_id IN (`+ph+`)`, args...); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx,
			`DELETE FROM epg_channels WHERE id IN (`+ph+`)`, args...); err != nil {
			return err
		}
	}
	s.invalidateSnapshot()
	return nil
}

// InsertProgrammes 批量写入节目：uk_channel_start 冲突时更新内容
// （历史数据保留策略下，同一节目多轮同步以源数据最新内容为准）。
func (s *Store) InsertProgrammes(ctx context.Context, progs []Programme) error {
	const batch = 500
	var sb strings.Builder
	for start := 0; start < len(progs); start += batch {
		end := min(start+batch, len(progs))
		sb.Reset()
		sb.WriteString(`INSERT INTO epg_programmes
			(channel_id, start, stop, title, sub_title, descr, category) VALUES `)
		args := make([]any, 0, (end-start)*7)
		for i, p := range progs[start:end] {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?,?,?)")
			args = append(args, p.ChannelID, p.Start, p.Stop, p.Title, p.SubTitle, p.Descr, p.Category)
		}
		sb.WriteString(` ON DUPLICATE KEY UPDATE
			stop=VALUES(stop), title=VALUES(title), sub_title=VALUES(sub_title),
			descr=VALUES(descr), category=VALUES(category)`)
		if _, err := s.db.ExecContext(ctx, sb.String(), args...); err != nil {
			return fmt.Errorf("批量写入节目失败: %w", err)
		}
	}
	return nil
}

// CleanupProgrammes 删除 start 早于 before 的过期节目，
// 分批 DELETE ... LIMIT（MySQL 5.6 支持），避免超长事务锁表。
func (s *Store) CleanupProgrammes(ctx context.Context, before time.Time) (int64, error) {
	var total int64
	for {
		res, err := s.db.ExecContext(ctx,
			`DELETE FROM epg_programmes WHERE start < ? LIMIT 5000`, before)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += n
		if n < 5000 {
			return total, nil
		}
	}
}

// SweepOrphanSources 清理已从配置移除的源遗留数据，返回被清理的源名列表。
func (s *Store) SweepOrphanSources(ctx context.Context, keep []string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT source FROM epg_channels`)
	if err != nil {
		return nil, err
	}
	var all []string
	for rows.Next() {
		var src string
		if err := rows.Scan(&src); err != nil {
			rows.Close()
			return nil, err
		}
		all = append(all, src)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	keepSet := make(map[string]bool, len(keep))
	for _, k := range keep {
		keepSet[k] = true
	}
	var removed []string
	for _, src := range all {
		if !keepSet[src] {
			if err := s.DeleteSourceData(ctx, src); err != nil {
				return removed, err
			}
			removed = append(removed, src)
		}
	}
	return removed, nil
}

// Ping 探活（健康检查用）。
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}
