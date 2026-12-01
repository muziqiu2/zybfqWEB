package room

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestCreateAssignsUniqueCode(t *testing.T) {
	h := NewHub()

	seen := make(map[string]bool)
	for i := 0; i < 500; i++ {
		r, err := h.Create()
		if err != nil {
			t.Fatalf("第 %d 次创建失败: %v", i, err)
		}
		if len(r.Code) != 8 {
			t.Fatalf("房间码长度应为 8，实际 %q", r.Code)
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

// 房间码升到八位之后，长度与字符表都得守住：
// 八位是「凭证强度」的来源，短一位就把枚举空间砍掉 32 倍。
// validCode 在 main 包里，这里用等价的断言：长度恰好 8、每个字符都在码表内。
func TestCreateCodeIsEightCharsFromAlphabet(t *testing.T) {
	h := NewHub()

	r, err := h.Create()
	if err != nil {
		t.Fatal(err)
	}

	if len(r.Code) != 8 {
		t.Fatalf("房间码应为 8 位，实际 %q（%d 位）", r.Code, len(r.Code))
	}
	for i, c := range r.Code {
		if !strings.ContainsRune(codeAlphabet, c) {
			t.Fatalf("房间码第 %d 位 %q 不在码表内：%q", i, c, r.Code)
		}
	}
}

func TestAcquireRequiresExistingRoom(t *testing.T) {
	h := NewHub()

	if _, err := h.Acquire("AAAAAAAA"); err != ErrNoRoom {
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
	// 用固定前缀加序号而不是 randomCode()：填表过程必须是确定性的，
	// 不能依赖随机码不撞车（八位下几乎不会撞，但测试不该赌概率）。
	// 「T」在码表内而「0」不在，所以这些键也绝不会和真随机码撞上。
	h.mu.Lock()
	for i := 0; i < MaxRooms; i++ {
		h.rooms[fmt.Sprintf("T%05d", i)] = &Room{Code: "x", members: make(map[string]*Client)}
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

// lastUpdated 读房间最后一次 Apply 的时间戳。测试里没有并发，仍然走锁，
// 免得将来有人给状态加字段时这里变成数据竞争。
func lastUpdated(r *Room) int64 {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state.Updated
}

// 播放中补进度必须按经过的时间外推：前端只在 play/pause/seek/rate 发消息，
// 播放期间完全静默，若只回「上次有人操作时」的进度，一小时后进房会被对到错误位置。
func TestStateAtExtrapolatesWhilePlaying(t *testing.T) {
	h := NewHub()
	r, err := h.Create()
	if err != nil {
		t.Fatal(err)
	}

	r.Apply("play", 10, 1, "http://x/a.mp4")

	st := r.StateAt(time.UnixMilli(lastUpdated(r)).Add(30 * time.Second))
	if st.Time < 39.5 || st.Time > 40.5 {
		t.Fatalf("播放中 30 秒后进度应约为 40 秒，实际 %.3f", st.Time)
	}
}

// 暂停时进度是静止的，外推会把人拖到片尾。
func TestStateAtPausedDoesNotExtrapolate(t *testing.T) {
	h := NewHub()
	r, err := h.Create()
	if err != nil {
		t.Fatal(err)
	}

	r.Apply("play", 10, 1, "http://x/a.mp4")
	r.Apply("pause", 10, 1, "")

	st := r.StateAt(time.UnixMilli(lastUpdated(r)).Add(30 * time.Second))
	if st.Time < 9.5 || st.Time > 10.5 {
		t.Fatalf("暂停后进度应仍约为 10 秒，实际 %.3f", st.Time)
	}
}

// 倍速超出浏览器 video.playbackRate 的范围会把播放器写崩，服务端直接丢掉。
func TestApplyRejectsOutOfRangeRate(t *testing.T) {
	h := NewHub()
	r, err := h.Create()
	if err != nil {
		t.Fatal(err)
	}

	r.Apply("rate", 1, 100, "")

	if got := r.State().Rate; got != 1 {
		t.Fatalf("超范围的倍速应被忽略，实际 %v", got)
	}
}
