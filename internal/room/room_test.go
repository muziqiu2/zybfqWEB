package room

import (
	"strings"
	"testing"
)

func TestCreateAssignsUniqueCode(t *testing.T) {
	h := NewHub()

	seen := make(map[string]bool)
	for i := 0; i < 500; i++ {
		r, err := h.Create()
		if err != nil {
			t.Fatalf("第 %d 次创建失败: %v", i, err)
		}
		if len(r.Code) != 6 {
			t.Fatalf("房间码长度应为 6，实际 %q", r.Code)
		}
		if seen[r.Code] {
			t.Fatalf("房间码重复: %s", r.Code)
		}
		seen[r.Code] = true

		for _, c := range r.Code {
			if !strings.ContainsRune(codeAlphabet, c) {
				t.Fatalf("房间码含非法字符 %q", r.Code)
			}
		}
	}
}

func TestAcquireRequiresExistingRoom(t *testing.T) {
	h := NewHub()

	if _, err := h.Acquire("AAAAAA"); err != ErrNoRoom {
		t.Fatalf("不在的房间应返回 ErrNoRoom，实际 %v", err)
	}

	created, err := h.Create()
	if err != nil {
		t.Fatal(err)
	}

	got, err := h.Acquire(created.Code)
	if err != nil {
		t.Fatalf("已存在的房间应能加入: %v", err)
	}
	if got != created {
		t.Fatal("拿到的不是同一个房间")
	}
}

func TestMaxRooms(t *testing.T) {
	h := NewHub()

	// 直接把房间表填满到上限，验证不再分配。
	h.mu.Lock()
	for i := 0; i < MaxRooms; i++ {
		h.rooms[randomCode()] = &Room{Code: "x", members: make(map[string]*Client)}
	}
	h.mu.Unlock()

	if _, err := h.Create(); err != ErrTooManyRooms {
		t.Fatalf("达到上限后应返回 ErrTooManyRooms，实际 %v", err)
	}
}

func TestSweepRemovesIdleEmptyRooms(t *testing.T) {
	h := NewHub()

	r, err := h.Create()
	if err != nil {
		t.Fatal(err)
	}

	// 刚创建的空房间不该被立刻回收
	if n := h.Sweep(); n != 0 {
		t.Fatalf("刚刚的房间不该被回收，回收了 %d 个", n)
	}

	// 手动把它标记成很久以前
	r.mu.Lock()
	r.touched = r.touched.Add(-IdleTTL - 1)
	r.mu.Unlock()

	if n := h.Sweep(); n != 1 {
		t.Fatalf("过期空房间应被回收，实际回收 %d 个", n)
	}

	if _, err := h.Acquire(r.Code); err != ErrNoRoom {
		t.Fatal("回收后应查不到房间")
	}
}
