package store

import (
	"testing"
)

// snapFixture 快照测试数据：跨源同名多候选 + 宽松匹配场景 + 绑定（含悬空）。
func snapFixture() *channelSnapshot {
	all := []Channel{
		{ID: 1, Source: "A", Priority: 1, XmltvID: "now.tv", Name: "Now新闻台", SearchKey: SearchKey("Now新闻台")},
		{ID: 2, Source: "B", Priority: 5, XmltvID: "gd-b.tv", Name: "广东卫视", SearchKey: SearchKey("广东卫视")},
		{ID: 3, Source: "A", Priority: 1, XmltvID: "gd-a.tv", Name: "广东卫视", SearchKey: SearchKey("广东卫视")},
		{ID: 4, Source: "A", Priority: 1, XmltvID: "hoy.tv", Name: "HOY 77", SearchKey: SearchKey("HOY 77")},
		{ID: 5, Source: "A", Priority: 1, XmltvID: "phx.tv", Name: "凤凰中文频道", SearchKey: SearchKey("凤凰中文频道")},
		{ID: 6, Source: "A", Priority: 1, XmltvID: "hntv.tv", Name: "湖南卫视", SearchKey: SearchKey("湖南卫视")},
		{ID: 7, Source: "C", Priority: 9, XmltvID: "cctv2.tv", Name: "CCTV2", SearchKey: SearchKey("CCTV2")},
	}
	bindings := BindingMap{
		"CCTV-2": 7,   // 纯别名：绑定名不在库内
		"CCTV1":  878, // 悬空绑定：目标行不存在
	}
	return newChannelSnapshot(all, bindings)
}

func TestFindInSnapshot(t *testing.T) {
	snap := snapFixture()

	// 绑定优先：请求名即绑定名，直接解析目标行
	if c := findInSnapshot(snap, "CCTV-2"); c == nil || c.ID != 7 {
		t.Errorf("CCTV-2 应按绑定命中 id=7, got %+v", c)
	}
	// 绑定匹配大小写不敏感（保持表 collation utf8mb4_general_ci 语义）
	if c := findInSnapshot(snap, "cctv-2"); c == nil || c.ID != 7 {
		t.Errorf("cctv-2 应按绑定（小写键）命中 id=7, got %+v", c)
	}
	// 悬空绑定回退名字匹配（目标行 878 不存在，同名请求不受影响）
	if c := findInSnapshot(snap, "CCTV1"); c != nil {
		t.Errorf("CCTV1 悬空绑定且无同名频道，应回退后不中，got %+v", c)
	}
	if c := findInSnapshot(snap, "湖南卫视"); c == nil || c.ID != 6 {
		t.Errorf("湖南卫视 应精确命中 id=6, got %+v", c)
	}
	// 精确名多源同名取最优（priority 小者优先）
	if c := findInSnapshot(snap, "广东卫视"); c == nil || c.ID != 3 {
		t.Errorf("广东卫视 应精确命中最优源 id=3, got %+v", c)
	}
	// 精确匹配保持大小写敏感：库内为「Now新闻台」，大写全名不精确命中，
	// 转而走宽松匹配同键命中 id=1
	if c := findInSnapshot(snap, "NOW新闻台"); c == nil || c.ID != 1 {
		t.Errorf("NOW新闻台 精确不中后应宽松命中 id=1, got %+v", c)
	}
	// xmltv_id 匹配
	if c := findInSnapshot(snap, "hoy.tv"); c == nil || c.ID != 4 {
		t.Errorf("hoy.tv 应按 xmltv_id 命中 id=4, got %+v", c)
	}
	// 宽松匹配：去空白/去尾缀（对齐 TestLooseMatch 场景）
	if c := findInSnapshot(snap, "HOY77"); c == nil || c.ID != 4 {
		t.Errorf("HOY77 应宽松命中 id=4, got %+v", c)
	}
	if c := findInSnapshot(snap, "凤凰中文"); c == nil || c.ID != 5 {
		t.Errorf("凤凰中文 应宽松命中 id=5, got %+v", c)
	}
	// 全不中返回 nil
	if c := findInSnapshot(snap, "不存在频道"); c != nil {
		t.Errorf("不存在频道 应返回 nil, got %+v", c)
	}
}

func TestNewChannelSnapshot(t *testing.T) {
	snap := snapFixture()

	// 同键多候选取最优：byName 按原始名键，byKey 按搜索键
	if c := snap.byName["广东卫视"]; c == nil || c.ID != 3 {
		t.Errorf("byName 跨源同名应取最优 id=3, got %+v", c)
	}
	if c := snap.byKey["now新闻"]; c == nil || c.ID != 1 {
		t.Errorf("byKey 同搜索键应命中 id=1, got %+v", c)
	}
	// 绑定原始键（ApplyBindings 口径）与查找键（小写）并存
	if id, ok := snap.bindings["CCTV-2"]; !ok || id != 7 {
		t.Errorf("bindings 应保留原始键 CCTV-2 -> 7, got %d,%v", id, ok)
	}
	if id, ok := snap.byLower["cctv-2"]; !ok || id != 7 {
		t.Errorf("byLower 应为小写键 cctv-2 -> 7, got %d,%v", id, ok)
	}
	// 空键不进索引（脏数据防线）
	if _, ok := snap.byKey[""]; ok {
		t.Errorf("空搜索键不应进 byKey 索引")
	}
}
