package messaging

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zhoudm1743/go-fast-framework/contracts"
)

// spillRecord 磁盘兜底记录；DueAt 非空表示尚未到期的延时消息。
type spillRecord struct {
	Message   contracts.RawMessage `json:"message"`
	DueAt     time.Time            `json:"due_at"`
	Reason    string               `json:"reason"`
	CreatedAt time.Time            `json:"created_at"`
	Path      string               `json:"-"`
}

// spillStore 本地磁盘最终兜底：先写 .tmp + fsync 再原子 rename，恢复后按时间序回补。
type spillStore struct {
	dir string
	mu  sync.Mutex
}

func newSpillStore(dir string) *spillStore {
	return &spillStore{dir: dir}
}

func (s *spillStore) Write(msg contracts.RawMessage, dueAt time.Time, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	dayDir := filepath.Join(s.dir, now.Format("20060102"))
	if err := os.MkdirAll(dayDir, 0o755); err != nil {
		return fmt.Errorf("[GoFast] messaging spill mkdir: %w", err)
	}
	rec := spillRecord{
		Message:   msg,
		DueAt:     dueAt,
		Reason:    reason,
		CreatedAt: now,
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	final := filepath.Join(dayDir, fmt.Sprintf("%d_%s.json", now.UnixNano(), msg.ID))
	tmp := final + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("[GoFast] messaging spill create: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("[GoFast] messaging spill rename: %w", err)
	}
	return nil
}

// List 按文件名（时间序）返回全部待回补记录。
func (s *spillStore) List() ([]spillRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var paths []string
	if _, err := os.Stat(s.dir); os.IsNotExist(err) {
		return nil, nil
	}
	err := filepath.WalkDir(s.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(path, ".json") {
			paths = append(paths, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)

	out := make([]spillRecord, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var rec spillRecord
		if err := json.Unmarshal(data, &rec); err != nil {
			continue
		}
		rec.Path = p
		out = append(out, rec)
	}
	return out, nil
}

func (s *spillStore) Remove(path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	_ = os.Remove(filepath.Dir(path))
	return nil
}

func (s *spillStore) Depth() int {
	recs, err := s.List()
	if err != nil {
		return 0
	}
	return len(recs)
}
