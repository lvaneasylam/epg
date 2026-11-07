package store

import (
	"reflect"
	"testing"
)

func TestNewHiddenNames(t *testing.T) {
	known := map[string]bool{"cctv1": true, "湖南卫视": true} // 写前已知（库内 ∪ 隐藏表，小写归一）
	rows := []sourceChannelRow{
		{id: 1, xid: "cctv1.tv", name: "CCTV1"},     // 旧行未改名：已知名，不登记
		{id: 2, xid: "new.tv", name: "新频道A"},        // 新行+首现名：登记
		{id: 3, xid: "dup.tv", name: "新频道A"},        // 源内同名（不同 xmltv）：去重
		{id: 4, xid: "cross.tv", name: "湖南卫视"},      // 新行但跨源同名：已展示过，不登记
		{id: 5, xid: "renamed.tv", name: "改名后的老频道"}, // 旧行改名：新对外名未经放行，登记
		{id: 6, xid: "case.tv", name: "cctv1"},       // 大小写变体：表 collation CI 语义下同已知，不登记
	}
	got := newHiddenNames(known, rows)
	want := []string{"新频道A", "改名后的老频道"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("newHiddenNames = %v, want %v", got, want)
	}
}
