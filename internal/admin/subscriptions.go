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
	mu            sync.Mutex
	session       [32]byte
	previous      string
	close         func()
	owner, review string
	account       subscription.Account
	models        []string
	message       string
	used          bool
	// A ZCode sign-in: the entry it used, the flow polling in the worker,
	// and the GLM Coding Plan key it minted.
	zlogin      string
	zkey        string
	flowZ       *subscription.ZCodeFlow
	plan, email string
}
type planRequest struct {
	Kind, Name, Previous, Owner, ID, Hash, Login string
	Review                                       string
	Models                                       []string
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
	org := current.Mode == "org"
	vault := subscription.Storage(org, s.deps.DB, s.deps.UserKey)
	action := r.PathValue("action")
	if action == "options" {
		var members []string
		if org {
			rows, err := s.deps.DB.Query("SELECT DISTINCT token_id FROM usage WHERE token_id LIKE 'org:%' AND status BETWEEN 200 AND 299 ORDER BY token_id")
			if err != nil {
				fail("无法读取成员列表")
				return
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if rows.Scan(&id) != nil {
					fail("成员记录不可用")
					return
				}
				members = append(members, id)
			}
			if rows.Err() != nil {
				fail("成员列表不完整")
				return
			}
		}
		writeJSON(w, 200, map[string]any{"mode": current.Mode, "members": members, "review": subscription.ReviewReady()})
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
			f.close()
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
	if action == "start" && q.Kind != "" && q.Kind != "chatgpt" && q.Kind != subscription.CodexKind && q.Kind != "zcode" {
		fail("不支持的登录类型")
		return
	}
	if action == "start" && q.Kind == "zcode" {
		if q.Login != "zai_cn" && q.Login != "bigmodel" {
			fail("请选择 ZCode 登录入口")
			return
		}
		flow, err := subscription.ZCodeStart(r.Context(), nil, q.Login)
		if err != nil {
			fail(err.Error())
			return
		}
		id := uuid.NewString()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		f = &pendingLogin{session: session, zlogin: q.Login}
		f.close = func() { cancel() }
		f.flowZ = flow
		s.logins.Store(id, f)
		go func() {
			auth, err := flow.Poll(ctx)
			f.mu.Lock()
			if err != nil {
				f.message = err.Error()
				f.mu.Unlock()
				return
			}
			f.zkey = auth.Key
			f.plan = auth.Plan
			f.email = auth.Email
			f.mu.Unlock()
			models, merr := subscription.ZCodeModels(ctx, auth.Key)
			f.mu.Lock()
			defer f.mu.Unlock()
			if merr != nil {
				f.message = merr.Error()
				return
			}
			f.models = models
		}()
		go func() { <-ctx.Done(); s.logins.Delete(id) }()
		writeJSON(w, 200, map[string]string{"id": id, "url": flow.URL})
		return
	}
	if action == "start" {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if !net.ParseIP(host).IsLoopback() || !config.IsLoopbackURL("http://"+r.Host) {
			fail("请通过本机回环地址打开管理台")
			return
		}
		if org {
			if !strings.HasPrefix(r.Host, "127.0.0.1:") || r.TLS != nil {
				fail("请从 127.0.0.1 的本机转发端口登录")
				return
			}
			if !validOrgOwner(q.Owner) {
				fail("请指定订阅本人的组织和成员 ID")
				return
			}
			if q.Review != "" && !subscription.ReviewReady() {
				fail("尚未配置审查 Bot 身份")
				return
			}
		} else if q.Review != "" {
			fail("个人模式不接受审查服务")
			return
		}
		a := subscription.Account{Kind: "chatgpt"}
		if !org {
			// The personal gateway signs in the Codex CLI's way; the org
			// binding keeps the direct-token flow, whose redirect is the
			// console's own address.
			a.Kind = subscription.CodexKind
		}
		if q.Previous != "" {
			var err error
			a, err = vault.Load(q.Previous)
			if err != nil || a.Kind != "chatgpt" && a.Kind != subscription.CodexKind || org && a.Owner != q.Owner || !org && a.Kind != subscription.CodexKind {
				fail("原账户不可用")
				return
			}
		}
		addr := r.Host
		redirect := "http://" + addr + "/auth/callback"
		var ln net.Listener
		var err error
		if a.Kind == subscription.CodexKind {
			// The Codex client allows one callback only: the Codex CLI's
			// address on 1455, which this gateway must hold for the sign-in.
			ln, err = net.Listen("tcp4", "127.0.0.1:1455")
			if err != nil {
				fail("本机 1455 端口被占用（Codex CLI 或 magpie 正在登录？），请稍后再试")
				return
			}
			addr = ln.Addr().String()
			redirect = subscription.Callback
		} else if !org {
			ln, err = net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				fail("无法启动本机授权回调")
				return
			}
			addr = ln.Addr().String()
			redirect = "http://" + addr + "/auth/callback"
		}
		login, link, err := vault.Start(redirect, a)
		if err != nil {
			if ln != nil {
				ln.Close()
			}
			fail(err.Error())
			return
		}
		id := uuid.NewString()
		f = &pendingLogin{session: session, previous: q.Previous, owner: q.Owner, review: q.Review}
		callback := func(out http.ResponseWriter, cb *http.Request) {
			out.Header().Set("Cache-Control", "no-store")
			out.Header().Set("Referrer-Policy", "no-referrer")
			if (cb.Host != addr && !(a.Kind == subscription.CodexKind && cb.Host == "localhost:1455")) || cb.URL.Query().Get("state") != login.State {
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
			if ln != nil {
				defer ln.Close()
			}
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
		}
		if org {
			// A forwarded console is already listening on the browser's loopback port.
			// Bind the callback to this browser as well as the one-use authorization state.
			cookieName := "gh_login_" + login.State
			proof := uuid.NewString()
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: proof, Path: "/auth/callback", MaxAge: 300, HttpOnly: true, SameSite: http.SameSiteLaxMode})
			s.callbacks.Store(login.State, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := r.Cookie(cookieName)
				if err != nil || c.Value != proof {
					http.Error(w, "Wrong browser", 403)
					return
				}
				http.SetCookie(w, &http.Cookie{Name: cookieName, Path: "/auth/callback", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
				callback(w, r)
			}))
			f.close = func() { s.callbacks.Delete(login.State) }
		} else {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /auth/callback", callback)
			srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 90 * time.Second}
			f.close = func() { srv.Close() }
			go func() {
				if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
					f.mu.Lock()
					f.message = "本机回调服务不可用"
					f.mu.Unlock()
				}
			}()
		}
		s.logins.Store(id, f)
		time.AfterFunc(5*time.Minute, func() { s.logins.Delete(id); f.close() })
		writeJSON(w, 200, map[string]string{"id": id, "url": link})
		return
	}
	if q.Hash == "" || q.Name == "" || strings.Contains(q.Name, "/") {
		fail("请检查渠道名称和配置版本")
		return
	}
	if action == "save" && q.Kind == "zcode" {
		if f == nil || f.zkey == "" || len(f.models) == 0 || len(q.Models) == 0 {
			fail("请先完成 ZCode 登录并选择模型")
			return
		}
		for _, m := range q.Models {
			if !slices.Contains(f.models, m) {
				fail("账户未提供该模型")
				return
			}
		}
		if err := provider.ProbePlanZCode(r.Context(), f.zkey, q.Models[0]); err != nil {
			fail("模型验证失败，请检查授权、额度和模型")
			return
		}
		if !s.applyZCode(w, q, f.zkey) {
			return
		}
		s.logins.Delete(q.ID)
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
	if org {
		if f == nil || q.Owner != f.owner || q.Review != f.review || !validOrgOwner(q.Owner) {
			fail("订阅归属或审查身份已变更，请重新授权")
			return
		}
	} else {
		if !strings.HasPrefix(q.Owner, "key:") {
			fail("请选择调用密钥")
			return
		}
		k, err := s.deps.Keys.Get(strings.TrimPrefix(q.Owner, "key:"))
		if err != nil || !k.Enabled || k.ExpiresAt > 0 && k.ExpiresAt <= time.Now().Unix() {
			fail("调用密钥不可用")
			return
		}
	}
	if f == nil || len(f.models) == 0 || q.Previous != f.previous || q.Kind != f.account.Kind && !(q.Kind == "chatgpt" && f.account.Kind == subscription.CodexKind) {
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
	a.Review = q.Review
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
		f.close()
		s.logins.Delete(q.ID)
	}
}

// applyZCode stores a ZCode sign-in's GLM Coding Plan channel: the plan key
// in the settings store, the provider pointing at it. The key rides the same
// store a channel key typed into the console uses (db:<name>).
func (s *Server) applyZCode(w http.ResponseWriter, q planRequest, key string) bool {
	res, err := s.deps.Live.ApplySerialized("web:providers", q.Hash, func(prev *live.Snapshot) ([]byte, func(), error) {
		raw := prev.Cfg.RawCopy()
		for _, p := range raw.Providers {
			if p.Name == q.Name {
				return nil, nil, errors.New("渠道名称已存在")
			}
		}
		prevVal, prevErr := getSetting(s.deps.DB, "provider_key:"+q.Name)
		if err := setSetting(s.deps.DB, "provider_key:"+q.Name, key); err != nil {
			return nil, nil, err
		}
		rollback := func() {
			if prevErr == nil {
				_ = setSetting(s.deps.DB, "provider_key:"+q.Name, prevVal)
			} else {
				_, _ = s.deps.DB.Exec(`DELETE FROM settings WHERE k=?`, "provider_key:"+q.Name)
			}
		}
		raw.Providers = append(raw.Providers, config.Provider{
			Name: q.Name, BaseURL: subscription.ZCodeBase, KeyRef: "db:" + q.Name, Target: "external", Models: q.Models,
		})
		b, err := config.MarshalRaw(raw)
		if err != nil {
			rollback()
			return nil, nil, err
		}
		return b, rollback, nil
	})
	if err != nil {
		s.writeApplyErr(w, err)
		return false
	}
	s.writeApplyOK(w, res)
	return true
}

func (s *Server) applyPlan(w http.ResponseWriter, q planRequest, a *subscription.Account) bool {
	vault := subscription.Storage(s.deps.Live.Current().Cfg.Mode == "org", s.deps.DB, s.deps.UserKey)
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
		p := config.Provider{ReviewLogin: q.Review, Name: q.Name, Owner: a.Owner, Subscription: id, BaseURL: subscription.Base(a.Kind), Target: "external", Models: q.Models}
		if idx < 0 {
			raw.Providers = append(raw.Providers, p)
		} else {
			raw.Providers[idx].Subscription = id
			raw.Providers[idx].Models = q.Models
			raw.Providers[idx].ReviewLogin = q.Review
		}
		b, e := config.MarshalRaw(raw)
		if e != nil {
			return nil, nil, e
		}
		if e = vault.Save(id, *a); e != nil {
			return nil, nil, errors.New("订阅凭据存储不可用，未保存渠道")
		}
		return b, func() { vault.Forget(id) }, nil
	})
	if err != nil {
		s.writeApplyErr(w, err)
		return false
	}
	if q.Previous != "" && vault.Forget(q.Previous) != nil {
		writeJSON(w, 200, map[string]any{"ok": true, "warning": "配置已生效，旧凭据清理失败，请检查订阅存储"})
		return true
	}
	s.writeApplyOK(w, res)
	return true
}

func validOrgOwner(id string) bool {
	tenant, user, ok := strings.Cut(strings.TrimPrefix(id, "org:"), "/")
	return strings.HasPrefix(id, "org:") && ok && tenant != "" && user != "" && len(id) <= 240 && !strings.ContainsAny(user, "/") && !strings.ContainsAny(id, " \t\r\n\x00|")
}

func (s *Server) orgCallback(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	handler, ok := s.callbacks.Load(r.URL.Query().Get("state"))
	if !ok || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "Invalid or expired login", 400)
		return
	}
	handler.(http.HandlerFunc)(w, r)
}
