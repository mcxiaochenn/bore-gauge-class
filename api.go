package main

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
)

const maxBodyBytes = 64 << 10

// Server 是纯 API 服务：页面由静态托管（EdgeOne / CDN）提供，
// 这里只负责跨域、鉴权和数据。
type Server struct {
	store    *Store
	token    string   // 课堂口令：教师端接口需要，学生端不需要
	corsAll  bool     // 允许任意来源
	corsList []string // 白名单来源
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /", s.handleIndex)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /api/ping", s.handlePing)

	mux.HandleFunc("POST /api/login", s.handleLogin)
	mux.HandleFunc("POST /api/report", s.handleReport)

	mux.HandleFunc("GET /api/board", s.handleBoard)
	mux.HandleFunc("GET /api/export.csv", s.handleExport)
	mux.HandleFunc("POST /api/reset", s.handleReset)

	return s.withCORS(mux)
}

// withCORS 处理跨域：前端在 EdgeOne，后端在另一台服务器，属于跨域请求。
// 不用 Cookie，口令走 X-Class-Token 请求头，所以默认允许 *。
func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin != "" && s.originAllowed(origin) {
			if s.corsAll || origin == "null" {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			} else {
				w.Header().Set("Access-Control-Allow-Origin", origin)
				w.Header().Add("Vary", "Origin")
			}
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, X-Class-Token")
			w.Header().Set("Access-Control-Max-Age", "86400")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) originAllowed(origin string) bool {
	if s.corsAll || origin == "null" {
		return true
	}
	o := strings.ToLower(strings.TrimRight(origin, "/"))
	for _, v := range s.corsList {
		if v == o {
			return true
		}
	}
	return false
}

func parseOrigins(v string) (list []string, all bool) {
	v = strings.TrimSpace(v)
	if v == "" || v == "*" {
		return nil, true
	}
	for _, p := range strings.Split(v, ",") {
		p = strings.ToLower(strings.TrimRight(strings.TrimSpace(p), "/"))
		if p != "" {
			list = append(list, p)
		}
	}
	if len(list) == 0 {
		return nil, true
	}
	return list, false
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "bore-gauge-class",
		"msg":     "这是 API 服务，页面在前端静态托管（frontend/）。",
		"ts":      nowMS(),
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

func (s *Server) handlePing(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ts": nowMS()})
}

// isTeacher 校验课堂口令，支持请求头或 ?k= 查询参数
// （导出 CSV 走浏览器直接下载，带不了自定义请求头）。
func (s *Server) isTeacher(r *http.Request) bool {
	got := r.Header.Get("X-Class-Token")
	if got == "" {
		got = r.URL.Query().Get("k")
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
}

func (s *Server) handleBoard(w http.ResponseWriter, r *http.Request) {
	if !s.isTeacher(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "需要课堂口令")
		return
	}
	writeJSON(w, http.StatusOK, s.store.Board())
}

func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if !s.isTeacher(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "需要课堂口令")
		return
	}
	data := s.store.CSV()
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="bore_gauge_scores.csv"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	if !s.isTeacher(r) {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "需要课堂口令")
		return
	}
	if err := s.store.Reset(); err != nil {
		log.Printf("清空数据落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	log.Printf("已清空本堂课数据")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string `json:"name"`
		Class string `json:"cls"`
		No    string `json:"no"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	name := clip(req.Name, 32)
	class := clip(req.Class, 32)
	no := clip(req.No, 16)
	if name == "" || class == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "请填写班级和姓名")
		return
	}

	sid, isNew, err := s.store.Login(class, no, name)
	if err != nil {
		log.Printf("签到落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	if isNew {
		log.Printf("签到 %s %s -> %s", class, name, sid)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "sid": sid, "name": name, "cls": class, "no": no, "is_new": isNew,
	})
}

func (s *Server) handleReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		SID      string         `json:"sid"`
		Progress *Progress      `json:"progress"`
		Read     *ReadStats     `json:"read"`
		Reasons  map[string]int `json:"reasons"`
	}
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, "bad_request", "请求格式不对")
		return
	}
	if req.SID == "" {
		writeErr(w, http.StatusBadRequest, "bad_request", "缺少 sid")
		return
	}

	if _, err := s.store.Report(req.SID, req.Progress, req.Read, req.Reasons); err != nil {
		if errors.Is(err, ErrUnknownSID) {
			writeErr(w, http.StatusNotFound, "unknown_sid", "本堂课没有你的签到记录，请重新签到")
			return
		}
		log.Printf("上报落盘失败: %v", err)
		writeErr(w, http.StatusInternalServerError, "storage", "数据保存失败，请稍后再试")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// decodeJSON 限制请求体大小，避免一个坏请求吃掉内存。
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	return json.NewDecoder(r.Body).Decode(v)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, kind, msg string) {
	writeJSON(w, code, map[string]any{"ok": false, "error": kind, "msg": msg})
}

// clip 去掉首尾空白并按字符截断，防止超长姓名把看板撑坏。
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return strings.TrimSpace(string(r))
}

const tokenAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// randToken 生成课堂口令 / 学生 sid，排除易混淆的 0/O/1/I。
func randToken(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(err)
	}
	out := make([]byte, n)
	for i, b := range buf {
		out[i] = tokenAlphabet[int(b)%len(tokenAlphabet)]
	}
	return string(out)
}
