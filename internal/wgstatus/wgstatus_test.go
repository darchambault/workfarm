package wgstatus

import "testing"

func TestParseText(t *testing.T) {
	text := "RESOURCE: proj-a\r\n\r\nWAITING\r\n  d90c03   pid 48464  03:26    P3  a [b]\r\n           \"label\"\r\n           also waits for: gpu\r\n  008f57   pid 26216  03:18    P3  a [b]\r\n\r\nRESOURCE: gpu\r\n\r\nRUNNING\r\n  f8dd55   pid 87416  10:33    P3  c [d]\r\n"
	q := ParseText([]byte(text))
	if q["proj-a"] != (Queue{Waiting: 2}) || q["gpu"] != (Queue{Running: 1}) {
		t.Errorf("parsed %+v", q)
	}
	all := ParseText([]byte("ALL WORKLOADS (--block-all)\n\nRUNNING\n  aaaaaa   pid 2  00:01    P3  bench [x]\n\nRESOURCE: a\n\nWAITING\n  bbbbbb   pid 3  00:01    P3  a [b]\n"))
	if got := For(all, []string{"A", "idle"}); got[0] != (Queue{Running: 1, Waiting: 1}) || got[1] != (Queue{Running: 1}) {
		t.Errorf("block-all not counted: %+v from %+v", got, all)
	}
	j, ok := ParseJSON([]byte(`{"resources":[{"resource":"GPU","running":[{}],"waiting":[{},{}]}]}`))
	if !ok || j["gpu"] != (Queue{Running: 1, Waiting: 2}) {
		t.Errorf("json %+v", j)
	}
}
