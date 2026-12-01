// Package room 维护「房间」的临时状态：谁在里面、看到第几秒、是否在播。
// 状态只存在内存里，进程重启即清空——这是有意的，房间本来就该是临时的。
package room

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

const (
	// MaxMembers 单个房间最多容纳的人数。两个人是常态，留点余量给一起看的朋友。
	MaxMembers = 8

	// IdleTTL 空房间保留多久后回收，避免房间码被无限占用。
	// 半小时足够覆盖「先建好房、再去找片子」的间隔；再长就只是堆无用房间。
	IdleTTL = 30 * time.Minute

	// SweepEvery 清理空房间的间隔。
	SweepEvery = 5 * time.Minute

	// MaxRooms 全局房间数上限。房间只在内存里，若不设上限，
	// 有人脚本刷房间码就能在回收窗口内把内存吃光。两万个房间约 6 MB，足够用。
	//
	// 房间码空间是 32^8 ≈ 1.1e12，两万个房间只占其中约 1.8e-8，
	// 所以随机生成撞车的概率可以忽略，上限纯粹是为了兜住内存。
	MaxRooms = 20000
)

// codeAlphabet 去掉了 I、O、0、1 这些容易看错的字符，剩 32 个。
// 32 能整除 256，所以取模不会引入偏差。
// 表长必须是 2 的幂，randomCode 的「无损取模」全靠这一点。
const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

var (
	// ErrNoRoom 房间码不存在，或已经被回收。加入方应该看到明确的提示，
	// 而不是被悄悄塞进一个新建的空房间——那会让人以为对方没进来。
	ErrNoRoom = errors.New("房间不存在或已过期")

	// ErrRoomBusy 房间在，但人数已经到上限。
	ErrRoomBusy = errors.New("房间人数已满")

	// ErrTooManyRooms 服务器房间总量到了上限，暂时开不了新房。
	ErrTooManyRooms = errors.New("服务器房间数量已满")
)

// State 是房间当前的播放状态，新成员加入时用它对齐进度。
type State struct {
	URL     string  `json:"url"`
	Playing bool    `json:"playing"`
	Time    float64 `json:"time"`
	Rate    float64 `json:"rate"`
	Updated int64   `json:"updated"` // Unix 毫秒，用于补偿网络与排队造成的时间差
}

// Envelope 是客户端与服务端之间唯一的消息格式。
// 前端按 Type 分发，Action 只在 sync 消息里出现。
type Envelope struct {
	Type    string  `json:"type"`
	Action  string  `json:"action,omitempty"`
	Time    float64 `json:"time"`
	Rate    float64 `json:"rate"`
	URL     string  `json:"url,omitempty"`
	State   *State  `json:"state,omitempty"`
	Count   int     `json:"count,omitempty"`
	From    string  `json:"from,omitempty"`
	Self    string  `json:"self,omitempty"`
	Room    string  `json:"room,omitempty"` // welcome 里回给创建者，告诉他服务端分配的房间码
	Message string  `json:"message,omitempty"`
}

// Client 是一条连接在房间里的代表。Send 由写协程消费。
type Client struct {
	ID   string
	Send chan []byte
}

// Room 是一个房间。
type Room struct {
	Code    string
	mu      sync.RWMutex
	members map[string]*Client
	state   State
	touched time.Time
}

// Join 把连接放进房间，返回当前状态与人数。房间满了返回 ok=false。
func (r *Room) Join(c *Client) (State, int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.members) >= MaxMembers {
		return State{}, len(r.members), false
	}
	r.members[c.ID] = c
	r.touched = time.Now()
	return r.stateAtLocked(time.Now()), len(r.members), true
}

// Leave 移除连接，返回剩余人数。
func (r *Room) Leave(id string) int {
	r.mu.Lock()
	defer r.mu.Unlock()

	delete(r.members, id)
	r.touched = time.Now()
	return len(r.members)
}

// Apply 把一条同步指令写进房间状态，返回更新后的状态。
func (r *Room) Apply(action string, t, rate float64, url string) State {
	r.mu.Lock()
	defer r.mu.Unlock()

	switch action {
	case "play":
		r.state.Playing = true
	case "pause":
		r.state.Playing = false
	case "uri":
		r.state.URL = url
	}

	if t >= 0 {
		r.state.Time = t
	}
	// 上下界既是浏览器 video.playbackRate 的实际取值范围，也顺手挡掉 NaN——
	// NaN 参与比较恒为 false，不写进去就保持原值。
	if rate >= 0.25 && rate <= 4 {
		r.state.Rate = rate
	}
	r.state.Updated = time.Now().UnixMilli()
	r.touched = time.Now()

	return r.state
}

// Broadcast 把消息发给房间内所有人。
func (r *Room) Broadcast(env Envelope) {
	r.BroadcastExcept(env, "")
}

// BroadcastExcept 广播时跳过一个人——通常是发起者自己，没必要收自己的回声。
// 发不出去的连接直接跳过，不让一个人拖慢整个房间。
func (r *Room) BroadcastExcept(env Envelope, except string) {
	b, err := json.Marshal(env)
	if err != nil {
		return
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	for id, c := range r.members {
		if id == except {
			continue
		}
		select {
		case c.Send <- b:
		default:
		}
	}
}

// State 返回当前播放状态的快照，用于应答「对齐进度」。
func (r *Room) State() State {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.stateAtLocked(time.Now())
}

// stateAtLocked 返回 now 时刻的状态快照。播放中按 (now-Updated)*Rate 向前推进 Time，
// 并把 Updated 重置为 now —— 对外声称「这就是此刻」，客户端只剩 RTT 的误差。
// 只在「补进度」的读路径上用；Apply 的返回值不能外推，否则广播时 RTT 会被算两遍。
// 调用方必须已持锁（读锁或写锁均可），这里不再加锁。
func (r *Room) stateAtLocked(now time.Time) State {
	st := r.state
	if st.Playing && st.Rate > 0 && st.Updated > 0 {
		if d := now.Sub(time.UnixMilli(st.Updated)).Seconds(); d > 0 {
			st.Time += d * st.Rate
		}
	}
	st.Updated = now.UnixMilli()
	return st
}

// StateAt 给测试与外部观察用：以调用方给定的时刻计算状态，自己加读锁。
func (r *Room) StateAt(now time.Time) State {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.stateAtLocked(now)
}

// Snapshot 返回当前人数，用于外部观测。
func (r *Room) Snapshot() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.members)
}

// Hub 管理所有房间。
type Hub struct {
	mu    sync.RWMutex
	rooms map[string]*Room
}

func NewHub() *Hub {
	return &Hub{rooms: make(map[string]*Room)}
}

// randomCode 生成一个八位房间码。用 crypto/rand 而不是 math/rand：
// 房间码是唯一的访问凭证，可预测的随机数等于没有门锁。
// 八位、32 字符表给出 32^8 ≈ 1.1e12 种组合，暴力枚举 60 次/分钟要跑上千年。
func randomCode() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return ""
	}
	out := make([]byte, 8)
	for i, b := range buf {
		out[i] = codeAlphabet[int(b)%len(codeAlphabet)]
	}
	return string(out)
}

// Create 新建一个房间，房间码由服务端分配，保证不与现有房间重复。
// 这是唯一会创建房间的入口——加入方永远走 Acquire，不会凭空造房。
func (h *Hub) Create() (*Room, error) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if len(h.rooms) >= MaxRooms {
		return nil, ErrTooManyRooms
	}

	// 万亿量级的空间里连撞十六次，只可能是房间已经堆满了。
	for i := 0; i < 16; i++ {
		code := randomCode()
		if code == "" {
			return nil, ErrTooManyRooms
		}
		if _, exists := h.rooms[code]; exists {
			continue
		}

		r := &Room{
			Code:    code,
			members: make(map[string]*Client),
			state:   State{Rate: 1},
			touched: time.Now(),
		}
		h.rooms[code] = r
		return r, nil
	}

	return nil, ErrTooManyRooms
}

// Acquire 加入一个已存在的房间。不存在就报错，不新建。
func (h *Hub) Acquire(code string) (*Room, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	r, ok := h.rooms[code]
	if !ok {
		return nil, ErrNoRoom
	}
	return r, nil
}

// Sweep 回收长时间空置的房间。
func (h *Hub) Sweep() int {
	h.mu.Lock()
	defer h.mu.Unlock()

	removed := 0
	for code, r := range h.rooms {
		r.mu.RLock()
		empty := len(r.members) == 0
		idle := time.Since(r.touched) > IdleTTL
		r.mu.RUnlock()

		if empty && idle {
			delete(h.rooms, code)
			removed++
		}
	}
	return removed
}

// Stats 返回房间总数与在线上人数，供 /healthz 使用。
func (h *Hub) Stats() (rooms, online int) {
	h.mu.RLock()
	defer h.mu.RUnlock()

	rooms = len(h.rooms)
	for _, r := range h.rooms {
		online += r.Snapshot()
	}
	return rooms, online
}
