package limit

import (
	"testing"
	"time"
)

func TestConcurrentConnsPerIP(t *testing.T) {
	l := New(2, 0, time.Minute)

	if !l.Acquire("1.1.1.1") || !l.Acquire("1.1.1.1") {
		t.Fatal("前两条连接应当放行")
	}
	if l.Acquire("1.1.1.1") {
		t.Fatal("第三条连接应当被拒")
	}

	// 不同 IP 互不影响
	if !l.Acquire("2.2.2.2") {
		t.Fatal("另一个 IP 不应被牵连")
	}

	l.Release("1.1.1.1")
	if !l.Acquire("1.1.1.1") {
		t.Fatal("释放后应当能再占一条")
	}
}

func TestReleaseUnknownIP(t *testing.T) {
	l := New(2, 0, time.Minute)
	l.Release("9.9.9.9") // 不应 panic

	ips, conns := l.Stats()
	if ips != 0 || conns != 0 {
		t.Fatalf("未知 IP 释放后计数应为 0，实际 ips=%d conns=%d", ips, conns)
	}
}

func TestBuildWindow(t *testing.T) {
	l := New(0, 2, 80*time.Millisecond)

	if !l.AllowBuild("1.1.1.1") || !l.AllowBuild("1.1.1.1") {
		t.Fatal("窗口内前两次建房应当放行")
	}
	if l.AllowBuild("1.1.1.1") {
		t.Fatal("第三次建房应当被拒")
	}

	time.Sleep(120 * time.Millisecond)

	if !l.AllowBuild("1.1.1.1") {
		t.Fatal("窗口滑过后应当恢复")
	}
}

func TestUnlimited(t *testing.T) {
	l := New(0, 0, time.Minute)

	for i := 0; i < 100; i++ {
		if !l.Acquire("1.1.1.1") || !l.AllowBuild("1.1.1.1") {
			t.Fatal("0 应当表示不限制")
		}
	}
}

func TestSweepRemovesIdleEntries(t *testing.T) {
	l := New(2, 2, 50*time.Millisecond)

	l.AllowBuild("1.1.1.1")
	l.Acquire("1.1.1.1")
	l.Release("1.1.1.1")

	time.Sleep(120 * time.Millisecond)
	l.lastSweep = time.Now().Add(-2 * time.Minute) // 绕过最小间隔

	if n := l.Sweep(time.Now()); n == 0 {
		t.Fatal("过期的 IP 记录应当被清理")
	}

	ips, conns := l.Stats()
	if ips != 0 || conns != 0 {
		t.Fatalf("清理后应为空，实际 ips=%d conns=%d", ips, conns)
	}
}

// 加入失败的限流是防房间码枚举的那道闸：记满之前必须放行，
// 记满之后必须拦住，否则八位房间码也只是多跑几个小时的差别。
func TestJoinBlockedAfterRepeatedFailures(t *testing.T) {
	l := New(0, 0, time.Minute)

	for i := 0; i < maxJoinFails; i++ {
		if l.JoinBlocked("1.1.1.1") {
			t.Fatalf("第 %d 次失败时不该被拦（阈值 %d）", i+1, maxJoinFails)
		}
		l.MarkJoinFail("1.1.1.1")
	}

	if !l.JoinBlocked("1.1.1.1") {
		t.Fatalf("连续失败 %d 次后应当被拦", maxJoinFails)
	}

	// 别的来源不该被牵连：一个 IP 刷表不能把整站新用户挡在门外。
	if l.JoinBlocked("2.2.2.2") {
		t.Fatal("另一个 IP 不该被牵连")
	}
}

// 窗口滑过之后必须自动恢复，否则一次误输就永久把人锁在外面。
func TestJoinBlockedIgnoresExpiredFailures(t *testing.T) {
	l := New(0, 0, 60*time.Millisecond)

	for i := 0; i < maxJoinFails; i++ {
		l.MarkJoinFail("1.1.1.1")
	}
	if !l.JoinBlocked("1.1.1.1") {
		t.Fatalf("窗口内记满 %d 次后应当被拦", maxJoinFails)
	}

	time.Sleep(120 * time.Millisecond)

	if l.JoinBlocked("1.1.1.1") {
		t.Fatal("窗口滑过后应当恢复放行")
	}
}

// 裁剪之后 map 不能留下空壳：长期运行时这些僵尸 key 只增不减，
// 最终会把 maxEntries 占满，让真正需要记账的新来源无处可写。
func TestJoinFailsSweep(t *testing.T) {
	l := New(0, 0, 50*time.Millisecond)

	l.MarkJoinFail("1.1.1.1")
	l.MarkJoinFail("2.2.2.2")

	time.Sleep(120 * time.Millisecond)
	l.lastSweep = time.Now().Add(-2 * time.Minute) // 绕过最小间隔

	if n := l.Sweep(time.Now()); n == 0 {
		t.Fatal("过期的加入失败记录应当被清理")
	}

	l.mu.Lock()
	left := len(l.joinFails)
	l.mu.Unlock()

	if left != 0 {
		t.Fatalf("清理后加入失败表应为空，实际还剩 %d 条", left)
	}
}
