package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	log.SetFlags(log.Ltime)
	log.SetPrefix("[课堂] ")

	var (
		addr = flag.String("addr", env("ADDR", ":8000"), "监听地址，例如 :8000")
		data = flag.String("data", env("DATA_FILE", "data.json"), "数据文件路径")
	)
	flag.Parse()

	token := strings.TrimSpace(os.Getenv("CLASS_TOKEN"))
	if token == "" {
		token = randToken(6)
	}

	store, err := NewStore(*data)
	if err != nil {
		log.Fatalf("读取数据文件失败: %v", err)
	}

	srv := &Server{store: store, token: token}
	srv.corsList, srv.corsAll = parseOrigins(os.Getenv("CORS_ORIGINS"))

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	banner(*addr, *data, token, os.Getenv("CORS_ORIGINS"))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		log.Fatalf("启动失败: %v", err)
	case <-ctx.Done():
		log.Print("收到停止信号，正在退出…")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := httpSrv.Shutdown(shutdownCtx); err != nil {
			log.Printf("退出时仍有请求未完成: %v", err)
		}
	}
	log.Print("已停止")
}

func banner(addr, data, token, cors string) {
	host := "http://<服务器地址>" + addr
	if !strings.HasPrefix(addr, ":") {
		host = "http://" + addr
	}
	corsDesc := cors
	if corsDesc == "" || corsDesc == "*" {
		corsDesc = "*（允许任意来源；鉴权靠课堂口令，不靠 Cookie）"
	}

	log.Printf("内径百分表实训 · 课堂 API")
	log.Printf("监听地址   %s", addr)
	log.Printf("数据文件   %s", data)
	log.Printf("访问地址   %s", host)
	log.Printf("课堂口令   %s   （教师端接口用；学生端不需要）", token)
	log.Printf("CORS       %s", corsDesc)
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
