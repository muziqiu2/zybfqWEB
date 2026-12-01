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
