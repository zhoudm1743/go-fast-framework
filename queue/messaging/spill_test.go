package messaging

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

func TestSpillWriteListRemove(t *testing.T) {
	dir := t.TempDir()
	s := newSpillStore(dir)

	msg1 := contracts.RawMessage{ID: "m1", Topic: "fee", RequestID: "r1", Payload: []byte(`{"a":1}`)}
	msg2 := contracts.RawMessage{ID: "m2", Topic: "fee", Payload: []byte(`{"a":2}`), Delay: time.Hour}
	due := time.Now().Add(time.Hour)

	if err := s.Write(msg1, time.Time{}, "primary_down"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond)
	if err := s.Write(msg2, due, "redis_down"); err != nil {
		t.Fatal(err)
	}

	recs, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 2 || recs[0].Message.ID != "m1" || recs[1].Message.ID != "m2" {
		t.Fatalf("unexpected spill order: %+v", recs)
	}
	if recs[1].DueAt.IsZero() || string(recs[0].Message.Payload) != `{"a":1}` {
		t.Fatalf("spill payload lost: %+v", recs)
	}
	if s.Depth() != 2 {
		t.Fatalf("depth = %d, want 2", s.Depth())
	}

	if err := s.Remove(recs[0].Path); err != nil {
		t.Fatal(err)
	}
	if s.Depth() != 1 {
		t.Fatalf("depth after remove = %d, want 1", s.Depth())
	}
	// 空目录不影响后续写入，且无 .tmp 残留
	entries, _ := filepath.Glob(filepath.Join(dir, "**", "*.tmp"))
	if len(entries) != 0 {
		t.Fatalf("tmp files left: %v", entries)
	}
	_ = os.ErrNotExist
}
