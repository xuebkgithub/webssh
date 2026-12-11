package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pkg/sftp"

	"github.com/xuebkgithub/webssh/internal/files"
	"github.com/xuebkgithub/webssh/internal/resume"
)

func init() {
	register("files", command{"远程文件：ls <路径>、get <远端> <本地>、put <本地> <远端>", runFiles})
}

// filesKeep 是告诉 Agent 的续传保留时长。Gate 不开放续传通道，载体断了这次传输就结束。
const filesKeep = 2 * time.Minute

func runFiles(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		_, _ = fmt.Fprintln(stderr, "用法: webssh-client files ls <路径> | get <远端> <本地> | put <本地> <远端>")
		return 2
	}
	var want int
	var do func(ctx context.Context, c *sftp.Client, a []string, stdout io.Writer) error
	switch args[0] {
	case "ls":
		want, do = 1, filesLs
	case "get":
		want, do = 2, filesGet
	case "put":
		want, do = 2, filesPut
	default:
		_, _ = fmt.Fprintf(stderr, "未知的 files 子命令 %q，可用: ls、get、put\n", args[0])
		return 2
	}
	fs := flag.NewFlagSet("files "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := dataFlag(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	if fs.NArg() != want && (args[0] != "ls" || fs.NArg() != 0) {
		switch args[0] {
		case "ls":
			_, _ = fmt.Fprintln(stderr, "用法: webssh-client files ls [-data 目录] <路径>")
		case "get":
			_, _ = fmt.Fprintln(stderr, "用法: webssh-client files get [-data 目录] <远端> <本地>")
		default:
			_, _ = fmt.Fprintln(stderr, "用法: webssh-client files put [-data 目录] <本地> <远端>")
		}
		return 2
	}
	rc, code := loadRemote(*dataDir, stderr)
	if rc == nil {
		return code
	}
	defer rc.close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	carrier, err := rc.d.DialFiles(dctx, rc.node, filesKeep)
	cancel()
	if err != nil {
		reportRemoteErr(stderr, "files", err)
		return 1
	}
	stream := resume.NewInitiator()
	go func() {
		err := stream.Serve(carrier)
		if stream.ID() == "" {
			stream.Abort(err)
			return
		}
		// Gate 不开放续传通道：载体断了没有地方可以接回，这次传输到此为止。
		select {
		case <-stream.Done():
		default:
			stream.Abort(errors.New("到 Agent 的连接中断"))
		}
	}()
	select {
	case <-stream.Attached():
	case <-stream.Done():
		_, _ = fmt.Fprintln(stderr, "失败: 和 Agent 握手失败:", stream.Err())
		return 1
	case <-ctx.Done():
		_ = stream.Close()
		_, _ = fmt.Fprintln(stderr, "已中断")
		return 1
	}
	// 中断（Ctrl-C、被终止）时关掉流，进行中的读写随即出错，临时文件由各自的清理删掉。
	stopWatch := context.AfterFunc(ctx, func() { _ = stream.Close() })
	defer stopWatch()
	cl, err := sftp.NewClientPipe(stream, stream, sftp.UseConcurrentWrites(true), sftp.UseConcurrentReads(true))
	if err != nil {
		_ = stream.Close()
		_, _ = fmt.Fprintln(stderr, "失败: 打不开文件服务:", err)
		return 1
	}
	defer func() {
		_ = cl.Close()
		_ = stream.Close()
	}()
	if err := do(ctx, cl, fs.Args(), stdout); err != nil {
		if ctx.Err() != nil {
			_, _ = fmt.Fprintln(stderr, "已中断")
		} else {
			_, _ = fmt.Fprintln(stderr, "失败:", err)
		}
		return 1
	}
	return 0
}

func filesLs(_ context.Context, c *sftp.Client, a []string, stdout io.Writer) error {
	dir := "."
	if len(a) > 0 {
		dir = a[0]
	}
	list, err := c.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, fi := range list {
		name := fi.Name()
		if fi.IsDir() {
			name += "/"
		}
		_, _ = fmt.Fprintf(stdout, "%s %10d %s %s\n", fi.Mode(), fi.Size(), fi.ModTime().Local().Format("2006-01-02 15:04"), name)
	}
	return nil
}

// partName 是传输中的临时文件名：.<名>.webssh-part。
func partName(name string) string { return "." + name + files.PartSuffix }

// filesGet 下载：先写目标旁边的 .<名>.webssh-part，完整且大小对得上才改名。
// 任何一步失败都删掉临时文件，目标原有的内容不动。
func filesGet(_ context.Context, c *sftp.Client, a []string, stdout io.Writer) (err error) {
	remote, target := a[0], a[1]
	st, err := c.Stat(remote)
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("远端是目录，files get 只下载文件")
	}
	if fi, e := os.Stat(target); e == nil && fi.IsDir() {
		target = filepath.Join(target, path.Base(remote))
	}
	src, err := c.Open(remote)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	tmp := filepath.Join(filepath.Dir(target), partName(filepath.Base(target)))
	// 先删掉可能被人预先放好的同名文件或符号链接，再用 O_EXCL 新建：不顺着链接去写别处的文件。
	if rerr := os.Remove(tmp); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return rerr
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	n, err := io.Copy(f, src)
	if err != nil {
		return fmt.Errorf("下载中断: %w", err)
	}
	if n != st.Size() {
		return fmt.Errorf("下载不完整：收到 %d 字节，应为 %d 字节", n, st.Size())
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if perm := st.Mode().Perm(); perm != 0 {
		_ = os.Chmod(tmp, perm)
	}
	if err = os.Rename(tmp, target); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "已下载 %d 字节到 %s\n", n, target)
	return nil
}

// filesPut 上传：先写远端的 .<名>.webssh-part，完整后 PosixRename 成正式的名字。
// 失败时尽力删掉远端的临时文件，远端原有的文件不动。
func filesPut(_ context.Context, c *sftp.Client, a []string, stdout io.Writer) (err error) {
	local, remote := a[0], a[1]
	in, err := os.Open(local)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	if st.IsDir() {
		return errors.New("本地是目录，files put 只上传文件")
	}
	if fi, e := c.Stat(remote); e == nil && fi.IsDir() {
		remote = path.Join(remote, filepath.Base(local))
	}
	tmp := path.Join(path.Dir(remote), partName(path.Base(remote)))
	f, err := c.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = c.Remove(tmp)
		}
	}()
	n, err := io.Copy(f, in)
	if err != nil {
		return fmt.Errorf("上传中断: %w", err)
	}
	if n != st.Size() {
		return fmt.Errorf("上传不完整：发送了 %d 字节，应为 %d 字节", n, st.Size())
	}
	if err = f.Close(); err != nil {
		return err
	}
	if perm := st.Mode().Perm(); perm != 0 {
		_ = c.Chmod(tmp, perm)
	}
	if err = c.PosixRename(tmp, remote); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "已上传 %d 字节到 %s\n", n, remote)
	return nil
}
