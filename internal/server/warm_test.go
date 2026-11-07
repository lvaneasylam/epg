package server

import (
	"testing"

	"goepg/internal/store"
)

func TestWarmEntries(t *testing.T) {
	// channels 为 ApplyBindings 输出（同名绑定的代表已被替换为目标行），
	// byID 为库内全量行
	channels := []store.Channel{
		{ID: 1, Name: "CCTV2"},
		{ID: 9, Name: "CCTV5"}, // 同名绑定 CCTV5→9 的目标行（非代表行）
	}
	bindings := store.BindingMap{
		"CCTV-2": 1,   // 纯别名：绑定名不在库内
		"CCTV5":  9,   // 同名绑定：键与代表名重合，不重复产出
		"dead":   999, // 悬空绑定：目标行不存在，跳过
	}
	byID := map[int64]store.Channel{
		1: {ID: 1, Name: "CCTV2"},
		9: {ID: 9, Name: "CCTV5"},
	}

	entries := warmEntries(channels, bindings, byID)
	got := map[string]int64{}
	for _, e := range entries {
		got[e.chName] = e.channelID
	}
	want := map[string]int64{
		"CCTV2":  1, // 代表频道
		"CCTV5":  9, // 同名绑定：代表条目已指向绑定目标 9
		"CCTV-2": 1, // 纯别名：节目来源为目标行
	}
	if len(got) != len(want) {
		t.Fatalf("应产出 %d 条，got %d: %v", len(want), len(got), got)
	}
	for name, id := range want {
		if got[name] != id {
			t.Errorf("%s 应指向 id=%d, got %d", name, id, got[name])
		}
	}
	if _, ok := got["dead"]; ok {
		t.Errorf("悬空绑定不应产出条目")
	}
}
