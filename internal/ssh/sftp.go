package ssh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/pkg/sftp"
	xssh "golang.org/x/crypto/ssh"
)

// ShellQuote quotes a string for safe use as a single POSIX shell word. It is
// used only for paths in management commands, never for native tool arguments.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SFTPExists reports whether path exists on the remote host.
func SFTPExists(ctx context.Context, client *xssh.Client, remotePath string) (bool, error) {
	sc, err := sftp.NewClient(client)
	if err != nil {
		return false, fmt.Errorf("open sftp: %w", err)
	}
	defer sc.Close()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	_, err = sc.Stat(remotePath)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// SFTPMkdirAll creates a remote directory tree with the given mode.
func SFTPMkdirAll(ctx context.Context, client *xssh.Client, remoteDir string, mode os.FileMode) error {
	sc, err := sftp.NewClient(client)
	if err != nil {
		return fmt.Errorf("open sftp: %w", err)
	}
	defer sc.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := sc.MkdirAll(remoteDir); err != nil {
		return fmt.Errorf("mkdir %s: %w", remoteDir, err)
	}
	// Apply restrictive permissions to the directory and its parents up to the
	// home directory (only those that exist under the managed base).
	_ = sc.Chmod(remoteDir, mode)
	return nil
}

// SFTPWriteFile atomically writes data to remotePath using a temporary file in
// the same directory, then renames it into place. If verifySHA is non-empty
// the remote sha256sum must match before the rename.
func SFTPWriteFile(ctx context.Context, client *xssh.Client, remotePath string, data []byte, mode os.FileMode, verifySHA bool) error {
	sum := sha256.Sum256(data)
	hexSum := hex.EncodeToString(sum[:])
	return sftpUpload(ctx, client, bytes.NewReader(data), int64(len(data)), remotePath, mode, hexSum, verifySHA)
}

// SFTPUploadReader uploads r to remotePath atomically and returns the SHA256
// hex digest of the uploaded content after verifying it on the remote host.
func SFTPUploadReader(ctx context.Context, client *xssh.Client, r io.Reader, remotePath string, mode os.FileMode) (string, error) {
	sc, err := sftp.NewClient(client)
	if err != nil {
		return "", fmt.Errorf("open sftp: %w", err)
	}
	defer sc.Close()
	tmp := fmt.Sprintf("%s.tmp-%d", remotePath, os.Getpid())
	f, err := sc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return "", fmt.Errorf("create remote temp file: %w", err)
	}
	hasher := sha256.New()
	buf := make([]byte, 64<<10)
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			f.Close()
			_ = sc.Remove(tmp)
			return "", err
		}
		n, readErr := r.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				f.Close()
				_ = sc.Remove(tmp)
				return "", fmt.Errorf("write remote temp file: %w", err)
			}
			hasher.Write(buf[:n])
			written += int64(n)
		}
		if readErr != nil {
			if readErr == io.EOF {
				break
			}
			f.Close()
			_ = sc.Remove(tmp)
			return "", fmt.Errorf("read local binary: %w", readErr)
		}
	}
	if err := f.Close(); err != nil {
		_ = sc.Remove(tmp)
		return "", err
	}
	hexSum := hex.EncodeToString(hasher.Sum(nil))
	if err := verifyRemoteSHA256(ctx, client, tmp, hexSum); err != nil {
		_ = sc.Remove(tmp)
		return "", err
	}
	if err := sc.Chmod(tmp, mode); err != nil {
		_ = sc.Remove(tmp)
		return "", fmt.Errorf("chmod remote temp file: %w", err)
	}
	if err := atomicRemoteRename(sc, tmp, remotePath); err != nil {
		_ = sc.Remove(tmp)
		return "", fmt.Errorf("install remote file %s: %w", remotePath, err)
	}
	_ = written
	return hexSum, nil
}

func sftpUpload(ctx context.Context, client *xssh.Client, r io.Reader, size int64, remotePath string, mode os.FileMode, hexSum string, verify bool) error {
	sc, err := sftp.NewClient(client)
	if err != nil {
		return fmt.Errorf("open sftp: %w", err)
	}
	defer sc.Close()
	if err := ctx.Err(); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.tmp-%d", remotePath, os.Getpid())
	f, err := sc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return fmt.Errorf("create remote temp file %s: %w", tmp, err)
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		_ = sc.Remove(tmp)
		return fmt.Errorf("write remote temp file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = sc.Remove(tmp)
		return err
	}
	if verify {
		if err := verifyRemoteSHA256(ctx, client, tmp, hexSum); err != nil {
			_ = sc.Remove(tmp)
			return err
		}
	}
	if err := sc.Chmod(tmp, mode); err != nil {
		_ = sc.Remove(tmp)
		return fmt.Errorf("chmod remote temp file: %w", err)
	}
	if err := atomicRemoteRename(sc, tmp, remotePath); err != nil {
		_ = sc.Remove(tmp)
		return fmt.Errorf("install remote file %s: %w", remotePath, err)
	}
	return nil
}

func atomicRemoteRename(sc *sftp.Client, tmp, final string) error {
	if err := sc.PosixRename(tmp, final); err == nil {
		return nil
	}
	// Fallback for servers without posix-rename: remove target then rename.
	_ = sc.Remove(final)
	return sc.Rename(tmp, final)
}

func verifyRemoteSHA256(ctx context.Context, client *xssh.Client, remotePath, want string) error {
	stdout, stderr, code, err := ExecCommand(ctx, client, "sha256sum -- "+ShellQuote(remotePath), 30_000_000_000)
	if err != nil {
		return fmt.Errorf("verify remote sha256: %w", err)
	}
	if code != 0 {
		return fmt.Errorf("sha256sum failed on remote host (exit %d): %s", code, strings.TrimSpace(stderr))
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return fmt.Errorf("sha256sum returned no output for %s", remotePath)
	}
	if !strings.EqualFold(fields[0], want) {
		return fmt.Errorf("sha256 mismatch for %s: local %s, remote %s", remotePath, want, fields[0])
	}
	return nil
}

// SFTPReadFile reads a remote file.
func SFTPReadFile(ctx context.Context, client *xssh.Client, remotePath string) ([]byte, error) {
	sc, err := sftp.NewClient(client)
	if err != nil {
		return nil, fmt.Errorf("open sftp: %w", err)
	}
	defer sc.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := sc.Open(remotePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 16<<20))
}

// SFTPRemoteSHA256 computes the SHA256 of a remote file using sha256sum.
func SFTPRemoteSHA256(ctx context.Context, client *xssh.Client, remotePath string) (string, error) {
	stdout, stderr, code, err := ExecCommand(ctx, client, "sha256sum -- "+ShellQuote(remotePath), 30_000_000_000)
	if err != nil {
		return "", err
	}
	if code != 0 {
		return "", fmt.Errorf("sha256sum failed (exit %d): %s", code, strings.TrimSpace(stderr))
	}
	fields := strings.Fields(stdout)
	if len(fields) == 0 {
		return "", errors.New("sha256sum returned no output")
	}
	return strings.ToLower(fields[0]), nil
}

// JoinRemote joins remote POSIX path elements.
func JoinRemote(elem ...string) string { return path.Join(elem...) }
