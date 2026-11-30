package main

import (
	"context"
	"embed"
	"errors"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

//go:embed web
var webFS embed.FS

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
	publicBase := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_BASE_URL")), "/")

	web, err := fs.Sub(webFS, "web")
	if err != nil {
		log.Fatalf("打包资源损坏: %v", err)
	}
	static, err := fs.Sub(webFS, "web/static")
	if err != nil {
		log.Fatalf("打包资源损坏: %v", err)
	}

	store, err := NewStore(*data)
	if err != nil {
		log.Fatalf("读取数据文件失败: %v", err)
	}

	srv := &Server{store: store, token: token, publicBase: publicBase, web: web, static: static}

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	banner(*addr, *data, token, publicBase)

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

func banner(addr, data, token, publicBase string) {
	host := publicBase
	if host == "" {
		if strings.HasPrefix(addr, ":") {
			host = "http://<服务器地址>" + addr
		} else {
			host = "http://" + addr
		}
	}

	log.Printf("内径百分表实训 · 课堂系统（Go 版）")
	log.Printf("监听地址   %s", addr)
	log.Printf("数据文件   %s", data)
	log.Printf("教师端     %s/?k=%s", host, token)
	log.Printf("学生端     %s/student", host)
	log.Printf("课堂口令   %s   （教师端用；学生端不需要）", token)
	if publicBase != "" {
		log.Printf("公网地址   已配置 PUBLIC_BASE_URL=%s，二维码固定指向它", publicBase)
	} else {
		log.Printf("公网地址   未配置 PUBLIC_BASE_URL，二维码按浏览器当前地址生成")
	}
}

func env(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}
