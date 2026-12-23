// Package outputdeliver copies the files of an approved output from Files
// Connect into the owner's shared workspace volume.
package outputdeliver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"
	"sandbox-backend-service/internal/filesconnect"
	"sandbox-backend-service/internal/output"
	"sandbox-backend-service/internal/outputruntime"
)

// OutputsDirectory is the workspace folder that holds one folder per output.
const OutputsDirectory = "outputs"

type Service interface {
	GetDelivery(context.Context, string) (filesconnect.Delivery, error)
	DownloadDeliveryFile(context.Context, string, string) (filesconnect.Download, error)
}

type Deliverer struct {
	Service   Service
	HTTP      *http.Client
	LogOutput io.Writer
}

// Run places the output reviewed under prefix in <volume>/outputs/<id>. Files are downloaded and
// verified in a hidden staging folder and appear together by rename, so readers
// never see a partial output. Running it again for a delivered output is a no-op.
func (d Deliverer) Run(ctx context.Context, volume, id, prefix string) error {
	if !output.IsSafeRelativePath(id) || filepath.Base(id) != id || strings.HasPrefix(id, ".") {
		return fmt.Errorf("invalid output ID")
	}
	delivery, err := d.Service.GetDelivery(ctx, id)
	if err != nil {
		return err
	}
	if !output.IsSafeRelativePrefix(prefix) || delivery.ReviewPrefix != prefix {
		return fmt.Errorf("delivery prefix mismatch")
	}
	files := delivery.Manifest.Files
	for _, file := range files {
		if filepath.Base(file.Path) != file.Path || file.ObjectKey != prefix+"output/"+file.Path {
			return fmt.Errorf("delivery files must be flat")
		}
	}

	root := filepath.Join(volume, OutputsDirectory)
	if err := os.Mkdir(root, 0o750); err != nil && !os.IsExist(err) {
		return fmt.Errorf("create outputs folder: %w", err)
	}
	if info, err := os.Lstat(root); err != nil || !info.IsDir() {
		return fmt.Errorf("outputs folder must be a directory")
	}
	destination := filepath.Join(root, id)
	if delivered(destination, files) {
		d.logf("[deliver] Output is already in the workspace")
		return nil
	}

	// Staging folders left by a killed attempt are never reused. Removal is best
	// effort: NFS keeps a folder while a notebook still has one of its files open.
	stagingPrefix := ".delivery-" + id + "-"
	d.removeStale(root, stagingPrefix)
	staging, err := os.MkdirTemp(root, stagingPrefix)
	if err != nil {
		return fmt.Errorf("create staging folder: %w", err)
	}
	defer os.RemoveAll(staging)
	incoming := filepath.Join(staging, "new")
	if err := os.Mkdir(incoming, 0o750); err != nil {
		return fmt.Errorf("create staging folder: %w", err)
	}

	client := &http.Client{Timeout: 10 * time.Minute}
	if d.HTTP != nil {
		*client = *d.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Jar = nil
	for index, file := range files {
		// URLs are short-lived, so each is requested just before it is used.
		target, err := d.Service.DownloadDeliveryFile(ctx, id, file.FileID)
		if err != nil {
			return err
		}
		if err := download(ctx, client, target.URL, filepath.Join(incoming, file.Path), file); err != nil {
			return fmt.Errorf("file %d: %w", index+1, err)
		}
		d.logf("[deliver] Verified file %d of %d (%d bytes)", index+1, len(files), file.Size)
	}

	// A folder that does not match the approved files is replaced as a whole.
	previous := filepath.Join(staging, "old")
	if err := os.Rename(destination, previous); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("replace existing output folder: %w", err)
	}
	if err := os.Rename(incoming, destination); err != nil {
		_ = os.Rename(previous, destination)
		return fmt.Errorf("publish output folder: %w", err)
	}
	d.logf("[deliver] Delivered %d files", len(files))
	return nil
}

func (d Deliverer) logf(format string, args ...any) {
	if d.LogOutput != nil {
		_, _ = fmt.Fprintf(d.LogOutput, format+"\n", args...)
	}
}

func (d Deliverer) removeStale(root, prefix string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			if err := os.RemoveAll(filepath.Join(root, entry.Name())); err != nil {
				d.logf("[deliver] Could not remove an old staging folder")
			}
		}
	}
}

// delivered reports whether directory holds exactly the expected files.
func delivered(directory string, files []output.ManifestFile) bool {
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() {
		return false
	}
	entries, err := os.ReadDir(directory)
	if err != nil || len(entries) != len(files) {
		return false
	}
	for _, file := range files {
		if !matches(filepath.Join(directory, file.Path), file) {
			return false
		}
	}
	return true
}

func matches(name string, expected output.ManifestFile) bool {
	f, err := outputruntime.OpenRegular(name, unix.O_RDONLY)
	if err != nil {
		return false
	}
	defer f.Close()
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(f, expected.Size+1))
	return err == nil && size == expected.Size && hex.EncodeToString(hash.Sum(nil)) == expected.SHA256
}

// download never includes the signed URL in an error.
func download(ctx context.Context, client *http.Client, rawURL, name string, expected output.ManifestFile) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return fmt.Errorf("download target must be HTTPS")
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return fmt.Errorf("invalid download request")
	}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("download failed")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("download returned HTTP %d", response.StatusCode)
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return fmt.Errorf("create workspace file: %w", err)
	}
	defer f.Close()
	hash := sha256.New()
	body := &readErrors{reader: io.LimitReader(response.Body, expected.Size+1)}
	size, err := io.Copy(io.MultiWriter(f, hash), body)
	if body.err != nil {
		return fmt.Errorf("download was interrupted")
	}
	if err != nil {
		return fmt.Errorf("write workspace file: %w", err)
	}
	if size != expected.Size || hex.EncodeToString(hash.Sum(nil)) != expected.SHA256 {
		return fmt.Errorf("downloaded file does not match the approved checksum")
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("write workspace file: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("write workspace file: %w", err)
	}
	return nil
}

// readErrors separates network read failures from workspace write failures.
type readErrors struct {
	reader io.Reader
	err    error
}

func (r *readErrors) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}
