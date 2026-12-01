// Package limit 按来源 IP 限制并发连接、建房频率与加入失败次数。
//
// 房间号是公开凭证，没有登录态，所以滥用成本必须由这一层兜住：
// 一个 IP 同时占几百条连接、或者脚本疯狂开房，都会把内存吃光；
// 而「加入」如果不限，房间码就能被拿来按分钟级枚举。
package limit

import (
	"sync"
	"time"
)

const (
	// 每个 IP 的记录最多存这么多条，防止有人伪造海量 IP 把 map 撑爆。
	// 每条记录不到 100 字节，二十万条约十几 MB，到顶就拒绝新 IP。
	maxEntries = 200000

	// maxJoinFails 窗口内允许的「加入失败」次数，正常用户远达不到。
	// 加错一位房间码、链接被截断都会记一次，但正常人一分钟重试不了这么多次；
	// 而枚举八位房间码需要百万级的尝试，这条限制让它彻底不可行。
	maxJoinFails = 30
)

// Limiter 是进程内的限流表，不落库、不跨实例。
type Limiter struct {
	mu        sync.Mutex
	conns     map[string]int
	builds    map[string][]time.Time
	joinFails map[string][]time.Time

	maxConns  int
	maxBuilds int
	window    time.Duration

	lastSweep time.Time
}

// New 创建一个限流器。maxConns 是单 IP 并发连接上限，
// maxBuilds 是窗口内允许新建的房间数，任一为 0 或负数表示不限制该维度。
// 「加入失败」的限流没有开关，恒定生效——它和建房额度是两回事。
func New(maxConns, maxBuilds int, window time.Duration) *Limiter {
	if window <= 0 {
		window = time.Minute
	}
	return &Limiter{
		conns:     make(map[string]int),
		builds:    make(map[string][]time.Time),
		joinFails: make(map[string][]time.Time),
		maxConns:  maxConns,
		maxBuilds: maxBuilds,
		window:    window,
		lastSweep: time.Now(),
	}
}

// Acquire 占一条并发连接。返回 false 表示该 IP 已达上限。
// 调用方必须在连接结束时调用 Release，否则计数会一直挂着。
func (l *Limiter) Acquire(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	n, seen := l.conns[ip]
	if !seen && len(l.conns) >= maxEntries {
		l.evictLocked()
	}

	if l.maxConns > 0 && n >= l.maxConns {
		return false
	}

	l.conns[ip] = n + 1
	return true
}

// evictLocked 在表满时腾出一格。原先这里是直接拒绝新来源，
// 等于让刷表的人把全站新用户挡在门外。
// 优先删计数为 0 的僵尸条目，实在没有就随便删一个——被删的来源
// 只是丢了一次限流记账，比让所有人都进不来代价小得多。
func (l *Limiter) evictLocked() {
	for k, n := range l.conns {
		if n == 0 {
			delete(l.conns, k)
			return
		}
	}
	for k := range l.conns {
		delete(l.conns, k)
		return
	}
}

// Release 归还一条并发连接。
func (l *Limiter) Release(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	n, ok := l.conns[ip]
	if !ok {
		return
	}

	if n <= 1 {
		delete(l.conns, ip)
		return
	}
	l.conns[ip] = n - 1
}

// AllowBuild 判断该 IP 此刻能否新建房间，并把这次计入窗口。
// 加入已有房间不消耗这个额度——那是正常使用，不该被拦。
func (l *Limiter) AllowBuild(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if l.maxBuilds <= 0 {
		return true
	}

	now := time.Now()
	cutoff := now.Add(-l.window)

	// 建房表同样不能被灌满：满了就挤掉一个旧来源，而不是让新来源永远建不了房。
	if _, ok := l.builds[ip]; !ok && len(l.builds) >= maxEntries {
		for k := range l.builds {
			delete(l.builds, k)
			break
		}
	}

	kept := l.builds[ip][:0]
	for _, t := range l.builds[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}

	if len(kept) >= l.maxBuilds {
		l.builds[ip] = kept
		return false
	}

	l.builds[ip] = append(kept, now)
	return true
}

// JoinBlocked 判断该来源在窗口内的「加入失败」次数是否已超限。
// 只统计失败：正常加入别人存在的房间不该被这条拦住。
func (l *Limiter) JoinBlocked(ip string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	ts, ok := l.joinFails[ip]
	if !ok {
		return false
	}

	// 先按窗口裁掉过期记录。裁完为空就把这个 key 删掉，
	// 否则长期运行下来 map 只增不减，最终被无数「只失败过一次」的 IP 撑满。
	cutoff := time.Now().Add(-l.window)
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) == 0 {
		delete(l.joinFails, ip)
		return false
	}

	l.joinFails[ip] = kept
	return len(kept) >= maxJoinFails
}

// MarkJoinFail 记一次加入失败。
func (l *Limiter) MarkJoinFail(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := time.Now()
	cutoff := now.Add(-l.window)

	// 加入失败表同样不能被灌满：满了就挤掉一个旧来源，
	// 而不是让新来源因为别人刷表而永久失去记账。
	if _, ok := l.joinFails[ip]; !ok && len(l.joinFails) >= maxEntries {
		for k := range l.joinFails {
			delete(l.joinFails, k)
			break
		}
	}

	// 写入前顺手裁一遍：这里不裁的话，一个持续重试的来源能让自己的
	// 时间戳切片无限增长，等于把内存上限交给了攻击者。
	kept := l.joinFails[ip][:0]
	for _, t := range l.joinFails[ip] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}

	l.joinFails[ip] = append(kept, now)
}

// Sweep 清理已经空闲且窗口过期的 IP 记录，返回删除条数。
// 建议几分钟调一次，防止长期运行时 map 只增不减。
func (l *Limiter) Sweep(now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()

	if now.Sub(l.lastSweep) < time.Minute {
		return 0
	}
	l.lastSweep = now

	cutoff := now.Add(-l.window)
	removed := 0

	for ip, ts := range l.builds {
		if len(ts) == 0 {
			delete(l.builds, ip)
			removed++
			continue
		}
		if ts[len(ts)-1].Before(cutoff) {
			delete(l.builds, ip)
			removed++
		}
	}

	for ip, n := range l.conns {
		if n == 0 {
			delete(l.conns, ip)
			removed++
		}
	}

	// 加入失败表：最后一条记录都已过期，说明这个来源在窗口内没再失败过。
	for ip, ts := range l.joinFails {
		if len(ts) == 0 || ts[len(ts)-1].Before(cutoff) {
			delete(l.joinFails, ip)
			removed++
		}
	}

	return removed
}

// Stats 返回当前记录数与在线连接数，用于健康检查和观测。
func (l *Limiter) Stats() (ips int, conns int) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for _, n := range l.conns {
		conns += n
	}
	return len(l.conns), conns
}
