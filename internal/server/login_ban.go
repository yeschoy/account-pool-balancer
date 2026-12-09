package server

import (
	"errors"
	"log"
	"net"
	"net/http"
	"sort"
	"time"

	"account-pool-balancer/internal/fsutil"
)

// An address that fails the console login loginBanFailures times within
// loginBanWindow is refused at the login until an admin lifts the ban. Only
// the login is blocked: existing sessions and the inference API are not.
// Loopback, private and link-local addresses are never banned, so a proxy
// whose client headers are missing cannot lock everyone out.
const (
	loginBanFailures = 15
	loginBanWindow   = time.Hour
)

var errLoginBanned = errors.New("该 IP 登录失败次数过多，已被封禁，请联系管理员解封")

type loginBan struct {
	IP       string    `json:"ip"`
	BannedAt time.Time `json:"bannedAt"`
	Failures int       `json:"failures"`
}

func bannableIP(ip string) bool {
	p := net.ParseIP(ip)
	return p != nil && !p.IsLoopback() && !p.IsPrivate() && !p.IsLinkLocalUnicast() && !p.IsUnspecified()
}

func (a *adminAuth) loadBans() {
	a.bans = map[string]loginBan{}
	if a.banPath == "" {
		return
	}
	var saved []loginBan
	if fsutil.ReadJSON(a.banPath, &saved) == nil {
		for _, b := range saved {
			if b.IP != "" {
				a.bans[b.IP] = b
			}
		}
	}
}

// saveBans writes the ban file (caller holds the lock).
func (a *adminAuth) saveBans() {
	if a.banPath == "" {
		return
	}
	if err := fsutil.WriteJSONCompactAtomic(a.banPath, a.banList()); err != nil {
		log.Printf("login bans: save: %v", err)
	}
}

// banList is sorted newest first (caller holds the lock).
func (a *adminAuth) banList() []loginBan {
	out := make([]loginBan, 0, len(a.bans))
	for _, b := range a.bans {
		out = append(out, b)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].BannedAt.After(out[j].BannedAt) })
	return out
}

func (a *adminAuth) banned(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.bans[ip]
	return ok
}

func (a *adminAuth) bansSnapshot() []loginBan {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.banList()
}

// unban lifts a ban and forgets the address's recent failures.
func (a *adminAuth) unban(ip string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.bans[ip]
	delete(a.bans, ip)
	delete(a.fails, ip)
	if ok {
		a.saveBans()
	}
	return ok
}

func (s *Server) apiLoginBans(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"bans": s.admin.bansSnapshot(), "failures": loginBanFailures, "windowMin": int(loginBanWindow / time.Minute)})
}

func (s *Server) apiUnbanLogin(w http.ResponseWriter, r *http.Request) {
	if !s.admin.unban(r.PathValue("ip")) {
		apiError(w, http.StatusNotFound, errors.New("该 IP 未被封禁"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
