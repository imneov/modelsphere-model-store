package downloader

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/modelsphere/model-store/internal/config"
	"github.com/modelsphere/model-store/internal/resolver"
)

// FetchRequest specifies a single download execution into a staging directory
// strictly located inside the user-configured target modelDir.
type FetchRequest struct {
	Source     resolver.ResolvedSource
	StagingDir string
}

// Fetcher downloads or stages model weights into req.StagingDir.
type Fetcher interface {
	Fetch(ctx context.Context, req FetchRequest) error
}

// MultiFetcher dispatches fetch requests by URI scheme:
//   - ms://org/repo          -> modelscope CLI
//   - hf://org/repo          -> huggingface-cli / hf CLI
//   - stage:///shared/path   -> native file copy (shared storage -> local NVMe)
//   - s3://bucket/prefix     -> aws s3 cp --recursive
type MultiFetcher struct {
	cfg config.DownloaderConfig
}

func NewMultiFetcher(cfg config.DownloaderConfig) *MultiFetcher {
	return &MultiFetcher{cfg: cfg}
}

func (f *MultiFetcher) Fetch(ctx context.Context, req FetchRequest) error {
	uri := strings.TrimSpace(req.Source.URI)
	switch {
	case strings.HasPrefix(uri, "stage://"):
		srcDir := strings.TrimPrefix(uri, "stage://")
		return copyDir(ctx, srcDir, req.StagingDir)
	case strings.HasPrefix(uri, "ms://"):
		repo := strings.TrimPrefix(uri, "ms://")
		return f.fetchModelScope(ctx, repo, req)
	case strings.HasPrefix(uri, "hf://"):
		repo := strings.TrimPrefix(uri, "hf://")
		return f.fetchHuggingFace(ctx, repo, req)
	case strings.HasPrefix(uri, "s3://"):
		return f.fetchS3(ctx, uri, req)
	default:
		return fmt.Errorf("unsupported model source scheme in URI %q (supported: ms://, hf://, stage://, s3://)", uri)
	}
}

func (f *MultiFetcher) fetchModelScope(ctx context.Context, repo string, req FetchRequest) error {
	args := []string{"download", "--model", repo, "--local_dir", req.StagingDir}
	if req.Source.Revision != "" {
		args = append(args, "--revision", req.Source.Revision)
	}
	for _, pat := range req.Source.AllowPatterns {
		args = append(args, "--include", pat)
	}
	for _, pat := range req.Source.IgnorePatterns {
		args = append(args, "--exclude", pat)
	}
	env := os.Environ()
	if req.Source.AuthToken != "" {
		env = append(env, "MODELSCOPE_API_TOKEN="+req.Source.AuthToken)
	}
	// Keep temporary download cache on the same modelDir filesystem rather than container rootfs.
	cacheDir := filepath.Join(filepath.Dir(req.StagingDir), ".cache", "modelscope")
	_ = os.MkdirAll(cacheDir, 0o755)
	env = append(env, "MODELSCOPE_CACHE="+cacheDir)
	return runCommand(ctx, f.cfg.ModelScopeCLI, args, env)
}

func (f *MultiFetcher) fetchHuggingFace(ctx context.Context, repo string, req FetchRequest) error {
	args := []string{"download", repo, "--local-dir", req.StagingDir}
	if req.Source.Revision != "" {
		args = append(args, "--revision", req.Source.Revision)
	}
	for _, pat := range req.Source.AllowPatterns {
		args = append(args, "--include", pat)
	}
	for _, pat := range req.Source.IgnorePatterns {
		args = append(args, "--exclude", pat)
	}
	env := os.Environ()
	if req.Source.AuthToken != "" {
		env = append(env, "HF_TOKEN="+req.Source.AuthToken, "HUGGING_FACE_HUB_TOKEN="+req.Source.AuthToken)
	}
	// Keep HF cache on the same user-configured modelDir filesystem so container rootfs never fills up.
	cacheDir := filepath.Join(filepath.Dir(req.StagingDir), ".cache", "huggingface")
	_ = os.MkdirAll(cacheDir, 0o755)
	env = append(env, "HF_HOME="+cacheDir)
	return runCommand(ctx, f.cfg.HuggingFaceCLI, args, env)
}

func (f *MultiFetcher) fetchS3(ctx context.Context, uri string, req FetchRequest) error {
	args := []string{"s3", "cp", "--recursive", uri, req.StagingDir}
	return runCommand(ctx, f.cfg.S3CLI, args, os.Environ())
}

func runCommand(ctx context.Context, bin string, args []string, env []string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 512 {
			msg = msg[len(msg)-512:]
		}
		if msg != "" {
			return fmt.Errorf("%s %s failed: %w (%s)", bin, strings.Join(args, " "), err, msg)
		}
		return fmt.Errorf("%s %s failed: %w", bin, strings.Join(args, " "), err)
	}
	return nil
}

// copyDir copies files from srcDir into dstDir cleanly, honoring context cancellation.
func copyDir(ctx context.Context, srcDir, dstDir string) error {
	info, err := os.Stat(srcDir)
	if err != nil {
		return fmt.Errorf("stat stage source %q: %w", srcDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("stage source %q is not a directory", srcDir)
	}
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return fmt.Errorf("mkdir staging %q: %w", dstDir, err)
	}

	return filepath.WalkDir(srcDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		rel, err := filepath.Rel(srcDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		return copyFile(ctx, p, target)
	})
}

func copyFile(ctx context.Context, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// Resume-friendly check: if dst already exists with exact same size, skip copying.
	srcInfo, err := in.Stat()
	if err != nil {
		return err
	}
	if dstInfo, statErr := os.Stat(dst); statErr == nil && dstInfo.Size() == srcInfo.Size() {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	tmp := dst + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}

	buf := make([]byte, 1024*1024)
	for {
		select {
		case <-ctx.Done():
			out.Close()
			_ = os.Remove(tmp)
			return ctx.Err()
		default:
		}
		n, readErr := in.Read(buf)
		if n > 0 {
			if _, writeErr := out.Write(buf[:n]); writeErr != nil {
				out.Close()
				_ = os.Remove(tmp)
				return writeErr
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			out.Close()
			_ = os.Remove(tmp)
			return readErr
		}
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}
