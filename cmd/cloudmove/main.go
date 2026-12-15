package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/gofrs/flock"
	"github.com/holll/cloudmove/internal/accounts"
	"github.com/holll/cloudmove/internal/drive"
	"github.com/holll/cloudmove/internal/local"
	"github.com/holll/cloudmove/internal/notify"
	"github.com/holll/cloudmove/internal/transfer"
	"github.com/holll/cloudmove/internal/web"
)

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Println("cloudmove", version)
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	flags := flag.NewFlagSet("cloudmove "+cmd, flag.ContinueOnError)
	data := flags.String("data", filepath.Join(home, ".cloudmove"), "私有数据与迁移缓存目录")
	var localDir string
	port := 8787
	if cmd == "serve" {
		flags.StringVar(&localDir, "local", "", "可选：作为本地网盘的独立目录")
		flags.IntVar(&port, "port", 8787, "本机监听端口")
	} else if cmd != "key" {
		return errors.New("用法：cloudmove [serve|key|version] [-h]")
	}
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "CloudMove · 本机网盘迁移\n  cloudmove serve [-port 8787] [-data 目录] [-local 目录]\n  cloudmove key [-data 目录]\n  cloudmove version")
		flags.PrintDefaults()
	}
	if err = flags.Parse(args); errors.Is(err, flag.ErrHelp) {
		return nil
	} else if err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("多余参数")
	}
	dir, err := filepath.Abs(*data)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0077 != 0) {
		return errors.New("请指定独立私有数据目录（权限 0700，不能是符号链接）")
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	key, err := accounts.Secret(filepath.Join(dir, "admin.key"))
	if err != nil {
		return err
	}
	if cmd == "key" {
		fmt.Println(key)
		return nil
	}
	lock := flock.New(filepath.Join(dir, "cloudmove.lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("该数据目录已被另一个 CloudMove 进程使用")
	}
	defer lock.Close()
	var disk drive.Driver
	if localDir != "" {
		loc, err := filepath.Abs(localDir)
		if err != nil {
			return err
		}
		loc, err = filepath.EvalSymlinks(loc)
		if err != nil {
			return err
		}
		if inside(loc, dir) || inside(dir, loc) {
			return errors.New("本地网盘与数据目录不能重叠")
		}
		d, err := local.Open(loc)
		if err != nil {
			return err
		}
		defer d.Close()
		disk = d
		// A task may survive a restart; do not redirect pending writes into another tree.
		binding := filepath.Join(dir, "local-root")
		old, err := os.ReadFile(binding)
		if errors.Is(err, os.ErrNotExist) {
			if err = os.WriteFile(binding, []byte(loc), 0600); err != nil {
				return err
			}
		} else if err != nil || string(old) != loc {
			return errors.New("本地网盘路径与首次启动不一致，请使用原路径或新的数据目录")
		}
	}
	a, err := accounts.New(dir, disk)
	if err != nil {
		return err
	}
	notifier, err := notify.FromEnv()
	if err != nil {
		return err
	}
	defer notifier.Close()
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		return err
	}
	defer ln.Close()
	// Persisted work must not start if binding the management port fails.
	engine, err := transfer.New(dir, a.Lookup, transfer.WithNotify(notifier.Send))
	if err != nil {
		return err
	}
	defer engine.Close()
	srv := &http.Server{Handler: web.New(key, dir, a, engine), ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 15 * time.Second, WriteTimeout: 150 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 16384}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	result := make(chan error, 1)
	go func() { result <- srv.Serve(ln) }()
	log.Printf("CloudMove 就绪：http://%s  ·  运行 cloudmove key 获取管理口令（自定义目录需带 -data）", ln.Addr())
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
	}
	timeout, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err = srv.Shutdown(timeout); err != nil {
		_ = srv.Close()
	}
	return err
}
func inside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && filepath.IsLocal(rel)
}
