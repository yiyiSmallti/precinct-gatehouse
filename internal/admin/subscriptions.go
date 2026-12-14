package admin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/config"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/live"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/provider"
	"github.com/yiyiSmallti/precinct-gatehouse/internal/subscription"
)

type pendingLogin struct {
	mu       sync.Mutex
	session  [32]byte
	previous string
	server   *http.Server
	account  subscription.Account
	models   []string
	message  string
	used     bool
}
type planRequest struct {
	Kind, Name, Previous, Owner, ID, Hash string
	Models                                []string
}

func (s *Server) subscriptionAction(w http.ResponseWriter, r *http.Request, _ string) {
	w.Header().Set("Cache-Control", "no-store")
	var q planRequest
	fail := func(msg string) { writeJSONError(w, 400, msg) }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&q) != nil {
		fail("无效请求")
		return
	}
	cookie, _ := r.Cookie(cookieName)
	session := sha256.Sum256([]byte(cookie.Value))
	current := s.deps.Live.Current().Cfg
	action := r.PathValue("action")
	if action == "options" {
		writeJSON(w, 200, map[string]any{"mode": current.Mode})
		return
	}
	var f *pendingLogin
	if q.ID != "" && action != "poll" && action != "cancel" && action != "save" {
		fail("无效登录操作")
		return
	}
	if q.ID != "" {
		raw, ok := s.logins.Load(q.ID)
		if !ok || raw.(*pendingLogin).session != session {
			fail("登录已过期")
			return
		}
		f = raw.(*pendingLogin)
		if action == "cancel" {
			s.logins.Delete(q.ID)
			f.server.Close()
			writeJSON(w, 200, map[string]bool{"ok": true})
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if _, ok := s.logins.Load(q.ID); !ok {
			fail("登录已过期")
			return
		}
		if f.message != "" {
			fail(f.message)
			return
		}
		if action == "poll" {
			writeJSON(w, 200, map[string]any{"models": f.models})
			return
		}
	}
	if action == "start" && q.Kind != "" && q.Kind != "chatgpt" {
		fail("不支持的登录类型")
		return
	}
	if action == "start" {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if current.Mode == "org" || !net.ParseIP(host).IsLoopback() || !config.IsLoopbackURL("http://"+r.Host) {
			fail("ChatGPT 个人登录需要在本机个人网关打开")
			return
		}
		a := subscription.Account{Kind: "chatgpt"}
		if q.Previous != "" {
			var err error
			a, err = subscription.Load(q.Previous)
			if err != nil || a.Kind != "chatgpt" {
				fail("原账户不可用")
				return
			}
		}
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			fail("无法启动本机授权回调")
			return
		}
		login, link, err := subscription.Start("http://"+ln.Addr().String()+"/auth/callback", a)
		if err != nil {
			ln.Close()
			fail(err.Error())
			return
		}
		id := uuid.NewString()
		mux := http.NewServeMux()
		f = &pendingLogin{session: session, previous: q.Previous, server: &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 90 * time.Second}}
		mux.HandleFunc("GET /auth/callback", func(out http.ResponseWriter, cb *http.Request) {
			out.Header().Set("Cache-Control", "no-store")
			out.Header().Set("Referrer-Policy", "no-referrer")
			if cb.Host != ln.Addr().String() || cb.URL.Query().Get("state") != login.State {
				http.Error(out, "Invalid callback", 400)
				return
			}
			f.mu.Lock()
			if f.used {
				f.mu.Unlock()
				http.Error(out, "Expired", 410)
				return
			}
			f.used = true
			f.mu.Unlock()
			defer ln.Close()
			ctx, cancel := context.WithTimeout(cb.Context(), 65*time.Second)
			defer cancel()
			var models []string
			err := login.Finish(ctx, cb.URL.Query(), &a)
			if err == nil {
				models, err = a.AvailableModels(ctx)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if err != nil {
				f.message = err.Error()
				http.Error(out, "登录失败，请返回 Gatehouse 查看详情。", 400)
				return
			}
			f.account = a
			f.models = models
			fmt.Fprint(out, "登录成功，请返回 Gatehouse 选择模型并保存。")
		})
		s.logins.Store(id, f)
		time.AfterFunc(5*time.Minute, func() { s.logins.Delete(id); f.server.Close() })
		go func() {
			if err := f.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
				f.mu.Lock()
				f.message = "本机回调服务不可用"
				f.mu.Unlock()
			}
		}()
		writeJSON(w, 200, map[string]string{"id": id, "url": link})
		return
	}
	if q.Hash == "" || q.Name == "" || strings.Contains(q.Name, "/") {
		fail("请检查渠道名称和配置版本")
		return
	}
	if action == "unlink" && q.Previous != "" {
		s.applyPlan(w, q, nil)
		return
	}
	if action != "save" || len(q.Models) == 0 || subscription.Base(q.Kind) == "" {
		fail("请选择账户和模型")
		return
	}
	if current.Mode == "org" || !strings.HasPrefix(q.Owner, "key:") {
		fail("请选择调用密钥")
		return
	}
	k, err := s.deps.Keys.Get(strings.TrimPrefix(q.Owner, "key:"))
	if err != nil || !k.Enabled || k.ExpiresAt > 0 && k.ExpiresAt <= time.Now().Unix() {
		fail("调用密钥不可用")
		return
	}
	if f == nil || len(f.models) == 0 || q.Previous != f.previous || q.Kind != f.account.Kind {
		fail("请先完成对应账户登录")
		return
	}
	for _, m := range q.Models {
		if !slices.Contains(f.models, m) {
			fail("账户未提供该模型")
			return
		}
	}
	a := f.account
	a.Owner = q.Owner
	if q.Hash != current.Hash() {
		fail("配置已变更，请刷新")
		return
	}
	if err := provider.ProbePlan(r.Context(), a, q.Models[0]); err != nil {
		var ue *provider.UpstreamError
		if errors.As(err, &ue) && ue.Status != 0 {
			fail(fmt.Sprintf("模型验证失败 (HTTP %d)，请检查授权、额度和模型", ue.Status))
		} else {
			fail("未收到有效的模型回复，请检查连接和模型")
		}
		return
	}
	if _, ok := s.logins.Load(q.ID); !ok || r.Context().Err() != nil {
		fail("授权已取消或过期")
		return
	}
	if s.applyPlan(w, q, &a) {
		s.logins.Delete(q.ID)
	}
}

func (s *Server) applyPlan(w http.ResponseWriter, q planRequest, a *subscription.Account) bool {
	id := uuid.NewString()
	res, err := s.deps.Live.ApplySerialized("web:providers", q.Hash, func(prev *live.Snapshot) ([]byte, func(), error) {
		raw := prev.Cfg.RawCopy()
		idx := -1
		for i, p := range raw.Providers {
			if p.Name == q.Name {
				if q.Previous == "" || p.Subscription != q.Previous || a != nil && (p.Owner != a.Owner || p.BaseURL != subscription.Base(a.Kind)) {
					return nil, nil, errors.New("渠道名称或账户归属冲突")
				}
				idx = i
			} else if q.Previous != "" && p.Subscription == q.Previous {
				return nil, nil, errors.New("账户仍被其他渠道引用")
			}
		}
		if idx < 0 && q.Previous != "" {
			return nil, nil, errors.New("原渠道已变更")
		}
		if a == nil {
			raw.Providers = slices.Delete(raw.Providers, idx, idx+1)
			b, e := config.MarshalRaw(raw)
			return b, nil, e
		}
		p := config.Provider{Name: q.Name, Owner: a.Owner, Subscription: id, BaseURL: subscription.Base(a.Kind), Target: "external", Models: q.Models}
		if idx < 0 {
			raw.Providers = append(raw.Providers, p)
		} else {
			raw.Providers[idx].Subscription = id
			raw.Providers[idx].Models = q.Models
		}
		b, e := config.MarshalRaw(raw)
		if e != nil {
			return nil, nil, e
		}
		if e = a.Save(id); e != nil {
			return nil, nil, errors.New("系统钥匙串不可用，未保存渠道")
		}
		return b, func() { subscription.Forget(id) }, nil
	})
	if err != nil {
		s.writeApplyErr(w, err)
		return false
	}
	if q.Previous != "" && subscription.Forget(q.Previous) != nil {
		writeJSON(w, 200, map[string]any{"ok": true, "warning": "配置已生效，旧凭据清理失败，请检查系统钥匙串"})
		return true
	}
	s.writeApplyOK(w, res)
	return true
}
