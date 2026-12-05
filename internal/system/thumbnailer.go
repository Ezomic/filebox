package system

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	ThumbSide   = 400
	PreviewSide = 2000

	// vipsSource makes vipsthumbnail read the already opened source from its standard input, so it never resolves a
	// user controlled path and a symlink swapped in meanwhile can not redirect it. It reads the descriptor itself rather
	// than reopening it through /proc, which the thumbnail account would not be allowed to do.
	vipsSource = "stdin"

	// ffmpegSource is the same descriptor through the only protocol ffmpeg may use, so a playlist or concat file
	// disguised as a video can not make it open other files or network addresses.
	ffmpegSource = "fd:"

	thumbTimeout    = 30 * time.Second
	maxImageBytes   = 256 << 20
	maxThumbOutput  = 32 << 20
	imageAddressMax = 3 << 30
	videoAddressMax = 4 << 30
	cpuSecondsMax   = 60
	maxToolStderr   = 2048
	outputName      = "out.jpg"
)

var (
	// ErrToolMissing means vipsthumbnail or ffmpeg is not installed.
	ErrToolMissing = errors.New("thumbnail tool is not installed")
	// ErrBadMedia means the file could not be turned into a picture: corrupt, not really an image, too big or too slow.
	ErrBadMedia = errors.New("could not render the file")
)

// Thumbnailer turns an image or a video into a JPEG no larger than side pixels on its longest edge.
type Thumbnailer interface {
	Render(ctx context.Context, src File, kind string, side int) ([]byte, error)
}

// ExecThumbnailer runs vipsthumbnail for images and ffmpeg for video posters. Arguments are fixed lists, never a shell,
// and no user text is ever part of them.
type ExecThumbnailer struct {
	// Tool paths are looked up on every call when empty, so installing a package needs no restart.
	Vips, FFmpeg, Nice, Prlimit, Sudo, Setpriv string
	Timeout                                    time.Duration
	// RunAs is the account the tools run as through sudo, so a decoder exploit lands in an account without the
	// panel's sudo rights or file access. Empty runs them as the panel itself.
	RunAs string
}

func NewExecThumbnailer() *ExecThumbnailer {
	return &ExecThumbnailer{}
}

func (e *ExecThumbnailer) find(configured, name string) string {
	if configured != "" {
		if _, err := os.Stat(configured); err != nil {
			return ""
		}

		return configured
	}
	found, err := exec.LookPath(name)
	if err != nil {
		return ""
	}

	return found
}

func (e *ExecThumbnailer) Render(ctx context.Context, src File, kind string, side int) ([]byte, error) {
	file, ok := src.(*os.File)
	if !ok {
		return nil, errors.New("the thumbnailer needs a file on disk")
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if kind == PhotoImage && info.Size() > maxImageBytes {
		return nil, fmt.Errorf("%w: image is larger than %d MiB", ErrBadMedia, maxImageBytes>>20)
	}

	tool, name, attempts, addressMax := e.Vips, "vipsthumbnail", func(out string) [][]string { return [][]string{vipsArgs(side, out)} }, int64(imageAddressMax)
	if kind == PhotoVideo {
		tool, name, attempts, addressMax = e.FFmpeg, "ffmpeg", func(out string) [][]string { return ffmpegArgs(side, out) }, int64(videoAddressMax)
	}
	tool = e.find(tool, name)
	if tool == "" {
		return nil, fmt.Errorf("%w: %s", ErrToolMissing, name)
	}

	dir, err := os.MkdirTemp("", "filebox-thumb-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if e.RunAs != "" {
		// The other account may create files here but not list or read what is already there.
		if err := os.Chmod(dir, 0o733); err != nil {
			return nil, err
		}
	}
	out := filepath.Join(dir, outputName)

	timeout := e.Timeout
	if timeout <= 0 {
		timeout = thumbTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var failure error
	for _, args := range attempts(out) {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
		if failure = e.run(runCtx, file, tool, addressMax, dir, args); failure == nil {
			if produced, err := os.Stat(out); err == nil && produced.Size() > 0 {
				break
			}
			failure = fmt.Errorf("%w: %s wrote no picture", ErrBadMedia, name)
		}
		if runCtx.Err() != nil {
			break
		}
	}
	if failure != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if runCtx.Err() != nil {
			return nil, fmt.Errorf("%w: %s took longer than %s", ErrBadMedia, name, timeout)
		}

		return nil, failure
	}

	return readRendered(dir)
}

func vipsArgs(side int, out string) []string {
	return []string{vipsSource, "--size", fmt.Sprintf("%dx%d>", side, side), "--rotate", "--eprofile", "srgb", "-o", out + "[Q=82,strip]"}
}

// The poster is taken a second in, because the first frame is often black. A clip shorter than that is retried from the start.
func ffmpegArgs(side int, out string) [][]string {
	var attempts [][]string
	for _, seek := range []string{"1", "0"} {
		attempts = append(attempts, []string{
			"-nostdin", "-hide_banner", "-loglevel", "error", "-threads", "1",
			"-protocol_whitelist", "fd", "-fd", "3", "-ss", seek, "-i", ffmpegSource, "-an", "-sn", "-frames:v", "1",
			"-vf", fmt.Sprintf("scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease", side, side),
			"-q:v", "4", "-y", out,
		})
	}

	return attempts
}

func (e *ExecThumbnailer) wrapper(addressMax int64) []string {
	var wrap []string
	if nice := e.find(e.Nice, "nice"); nice != "" {
		wrap = append(wrap, nice, "-n", "19")
	}
	if prlimit := e.find(e.Prlimit, "prlimit"); prlimit != "" {
		wrap = append(wrap, prlimit, "--as="+strconv.FormatInt(addressMax, 10), "--cpu="+strconv.Itoa(cpuSecondsMax), "--fsize="+strconv.Itoa(maxThumbOutput), "--")
	}

	return wrap
}

// asOtherUser puts sudo in front of argv. sudo clears the environment, so env sets it again, and setpriv stops the
// tool from gaining privileges through a setuid program. The sudo rule keeps descriptor 3 open.
func (e *ExecThumbnailer) asOtherUser(env, argv []string) ([]string, error) {
	sudo := e.find(e.Sudo, "sudo")
	if sudo == "" {
		return nil, fmt.Errorf("%w: sudo", ErrToolMissing)
	}
	wrapped := append([]string{sudo, "-n", "-u", e.RunAs, "--", "env", "-i"}, env...)
	if setpriv := e.find(e.Setpriv, "setpriv"); setpriv != "" {
		wrapped = append(wrapped, setpriv, "--no-new-privs")
	}

	return append(wrapped, argv...), nil
}

func (e *ExecThumbnailer) run(ctx context.Context, file *os.File, tool string, addressMax int64, dir string, args []string) error {
	argv := append(e.wrapper(addressMax), tool)
	argv = append(argv, args...)
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "TMPDIR=" + dir, "LC_ALL=C", "VIPS_CONCURRENCY=1", "OMP_NUM_THREADS=1", "VIPS_BLOCK_UNTRUSTED=1"}
	if e.RunAs != "" {
		var err error
		if argv, err = e.asOtherUser(env, argv); err != nil {
			return err
		}
	}

	stderr := &limitedBuffer{max: maxToolStderr}
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdin = file
	cmd.ExtraFiles = []*os.File{file}
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stderr = stderr
	cmd.WaitDelay = 2 * time.Second
	if e.RunAs != "" {
		// The panel may not kill the other account's tool, but sudo passes SIGTERM on to it.
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	}

	err := cmd.Run()
	var exited *exec.ExitError
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		return ctx.Err()
	case !errors.As(err, &exited):
		return fmt.Errorf("%w: %s: %v", ErrToolMissing, filepath.Base(tool), err)
	}

	return fmt.Errorf("%w: %s: %v: %s", ErrBadMedia, filepath.Base(tool), err, strings.TrimSpace(stderr.String()))
}

// readRendered reads the picture without following a link out of dir and without blocking on a FIFO, since a tool
// run as another account owns what it wrote there.
func readRendered(dir string) ([]byte, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	file, err := root.OpenFile(outputName, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("%w: the tool wrote no picture", ErrBadMedia)
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: the output is not a plain file", ErrBadMedia)
	}

	data, err := io.ReadAll(io.LimitReader(file, maxThumbOutput+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: the output is unreadable", ErrBadMedia)
	case len(data) == 0 || len(data) > maxThumbOutput:
		return nil, fmt.Errorf("%w: the picture has a bad size", ErrBadMedia)
	}

	return data, nil
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}

	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }
