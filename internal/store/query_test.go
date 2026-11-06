package store

import (
	"testing"
)

func TestSearchKey(t *testing.T) {
	cases := []struct{ in, want string }{
		{"Now新闻台", "now新闻"},          // 用户场景①：大小写统一 + 去尾缀「台」
		{"NOW新闻", "now新闻"},            // 与上同键 → 宽松互相命中
		{"HOY 77", "hoy77"},             // 用户场景③：去空格
		{"HOY77", "hoy77"},              // 与上同键
		{"凤凰中文频道", "凤凰中文"},           // 用户场景②：去尾缀「频道」
		{"CCTV 5 综合", "cctv5综合"},       // 中间空格同样去除 + 小写
		{"XX频道台", "xx"},                // 罕见叠缀迭代去净
		{"湖南卫视", "湖南卫视"},             // 与后缀无关的名字不动
		{"ＮＯＷ体育６６８", "now体育668"},    // 全角 ASCII/数字转半角 + 小写
		{"CCTV-5+", "cctv-5+"},          // 符号保留（避免 CCTV-5+ 与 CCTV-5 撞键误伤）
		{"　全角空格\t", "全角空格"},          // 全角空格 / tab
	}
	for _, c := range cases {
		if got := SearchKey(c.in); got != c.want {
			t.Errorf("SearchKey(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLooseMatch(t *testing.T) {
	// SearchKey 字段模拟入库产物（ReplaceSourceChannels 写入）
	all := []Channel{
		{ID: 1, Source: "A", Priority: 1, Name: "Now新闻台", SearchKey: SearchKey("Now新闻台")},
		{ID: 2, Source: "B", Priority: 5, Name: "NOW新闻台", SearchKey: SearchKey("NOW新闻台")},
		{ID: 3, Source: "A", Priority: 1, Name: "HOY 77", SearchKey: SearchKey("HOY 77")},
		{ID: 4, Source: "A", Priority: 1, Name: "凤凰中文频道", SearchKey: SearchKey("凤凰中文频道")},
		{ID: 5, Source: "A", Priority: 1, Name: "湖南卫视", SearchKey: SearchKey("湖南卫视")},
	}

	// 用户场景①：请求「NOW新闻」命中库内「Now新闻台」；多命中取最优源（priority 小）
	if c := looseMatch(all, "NOW新闻"); c == nil || c.ID != 1 {
		t.Errorf("NOW新闻 应宽松命中 id=1（最优源）, got %+v", c)
	}
	// 用户场景②：请求少「频道」尾缀
	if c := looseMatch(all, "凤凰中文"); c == nil || c.ID != 4 {
		t.Errorf("凤凰中文 应宽松命中 id=4, got %+v", c)
	}
	// 用户场景③：请求无空格，命中有空格的库内名
	if c := looseMatch(all, "HOY77"); c == nil || c.ID != 3 {
		t.Errorf("HOY77 应宽松命中 id=3, got %+v", c)
	}
	// 大小写反写同样命中
	if c := looseMatch(all, "hoy 77"); c == nil || c.ID != 3 {
		t.Errorf("hoy 77 应宽松命中 id=3, got %+v", c)
	}
	// 「湖南台」不应误伤（库内无搜索键为「湖南」的频道）
	if c := looseMatch(all, "湖南台"); c != nil {
		t.Errorf("湖南台 不应误伤命中 %+v", c)
	}
	if c := looseMatch(all, "湖南卫视台"); c == nil || c.ID != 5 {
		t.Errorf("湖南卫视台 应宽松命中 id=5, got %+v", c)
	}
	// 搜索键为空的查询名不参与宽松匹配
	if c := looseMatch(all, "　"); c != nil {
		t.Errorf("空白名不应命中, got %+v", c)
	}
}
