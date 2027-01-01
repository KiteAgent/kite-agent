package agent

import "testing"

// TestControlSteerCarriesID 校验插话/排队都带 id（inbox 靠它出队）。
func TestControlSteerCarriesID(t *testing.T) {
	c := NewControl()
	c.SteerWithID("i1", "mobile-1", "插一句")
	items := c.TakeSteerItems()
	if len(items) != 1 || items[0].ID != "i1" || items[0].ClientMessageID != "mobile-1" || items[0].Text != "插一句" {
		t.Fatalf("插话没带 id: %+v", items)
	}
	if c.HasSteer() {
		t.Error("取走后不应还有未消费插话")
	}
	// 旧接口仍然可用（CLI 路径）
	c.Steer("老的")
	if got := c.TakeSteer(); len(got) != 1 || got[0] != "老的" {
		t.Errorf("TakeSteer 回归: %v", got)
	}
	// 排队同口径
	c.QueueWithID("q1", "mobile-2", "排队")
	it := c.TakeQueueItem()
	if it.ID != "q1" || it.Text != "排队" {
		t.Errorf("排队没带 id: %+v", it)
	}
	c.Queue("老排队")
	if got := c.TakeQueue(); got != "老排队" {
		t.Errorf("TakeQueue 回归: %q", got)
	}
}
