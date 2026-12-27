package recovery

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path"
	"strings"
)

// Stage in private, unlinked files. Verify the complete download and validate the
// archive before reserving the job or starting any service on the target.
func (e *Engine) stage(ctx context.Context, p Preview, files map[int]*os.File) error {
	remaining := maxBytes
	for i, step := range p.Steps {
		if step.backup.Object == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		file, err := os.CreateTemp("", "migrator-restore-*")
		if err != nil {
			return errors.New("cannot stage archive")
		}
		files[i] = file
		if err = os.Remove(file.Name()); err != nil {
			return errors.New("cannot isolate temporary archive")
		}
		if err = e.download(ctx, step, file, remaining); err != nil {
			return err
		}
		size, err := file.Seek(0, io.SeekCurrent)
		if err != nil || size <= 0 || size > remaining {
			return errors.New("invalid staged size or recovery exceeds 4 GiB")
		}
		remaining -= size
		if _, err = file.Seek(0, io.SeekStart); err != nil {
			return errors.New("cannot read staged archive")
		}
	}
	return nil
}

func (e *Engine) download(ctx context.Context, step Step, file *os.File, limit int64) error {
	obj := *step.backup.Object
	stream, err := e.buckets[step.backup.Destination].OpenVerified(ctx, obj)
	if err != nil {
		return errors.New("S3 object unavailable or changed")
	}
	defer stream.Close()
	src := &io.LimitedReader{R: stream, N: obj.Size + 1}
	if step.Action == restorePG {
		err = decodePostgres(src, file, limit)
	} else {
		err = sanitizeTar(src, file, limit)
	}
	if err != nil || src.N != 1 {
		return errors.New("incomplete, oversized or unsupported backup archive")
	}
	return ctx.Err()
}

func decodePostgres(src io.Reader, dst io.Writer, limit int64) error {
	r, err := gzip.NewReader(src)
	if err != nil {
		return err
	}
	defer r.Close()
	var magic [5]byte
	if _, err = io.ReadFull(r, magic[:]); err != nil || string(magic[:]) != "PGDMP" {
		return errors.New("not a custom dump")
	}
	if _, err = dst.Write(magic[:]); err != nil {
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(r, limit+1))
	if err != nil || n < 1 || n+5 > limit {
		return errors.New("invalid or oversized PostgreSQL dump")
	}
	return nil
}

// A physical EOF is always premature for tar.Reader. Only its own EOF after
// reading two zero records is a valid end. Extra padding is read separately.
type tarSource struct {
	src  io.Reader
	read int
}

func (s *tarSource) Read(p []byte) (int, error) {
	n, err := s.src.Read(p)
	s.read += n
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

func sanitizeTar(src io.Reader, dst io.Writer, limit int64) error {
	input := &tarSource{src: src}
	tr := tar.NewReader(input)
	tw := tar.NewWriter(dst)
	files := 0
	seen := map[string]bool{}
	for count := 0; count < 100000; count++ {
		input.read = 0
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// Only the previous entry's padding and two zero records may
			// remain. Reject dangling PAX and GNU long-name headers.
			if files == 0 || input.read < 1024 || input.read >= 1536 {
				return errors.New("empty or truncated volume archive")
			}
			if err = checkPadding(src); err != nil {
				return err
			}
			return tw.Close()
		}
		if err != nil {
			return err
		}
		if h.Typeflag == tar.TypeDir && path.Clean(h.Name) == "." {
			continue
		}
		name := strings.TrimPrefix(h.Name, "./")
		name = strings.TrimSuffix(name, "/")
		if !validEntry(name, h) || seen[name] || h.Size > limit {
			return errors.New("unsafe volume archive")
		}
		seen[name] = true
		if h.Typeflag == tar.TypeReg {
			files++
		}
		limit -= h.Size
		clean := &tar.Header{Name: name, Typeflag: h.Typeflag, Size: h.Size, Mode: h.Mode & 0o777, Uid: h.Uid, Gid: h.Gid}
		if err = tw.WriteHeader(clean); err != nil {
			return err
		}
		if _, err = io.CopyN(tw, tr, h.Size); err != nil {
			return err
		}
	}
	return errors.New("too many archive entries")
}

func validEntry(name string, h *tar.Header) bool {
	return (h.Typeflag == tar.TypeReg || h.Typeflag == tar.TypeDir) && h.Linkname == "" && len(name) <= 1024 &&
		name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "../") && !strings.Contains(name, "\\") &&
		!path.IsAbs(name) && path.Clean(name) == name
}

func checkPadding(src io.Reader) error {
	data, err := io.ReadAll(io.LimitReader(src, 1<<20))
	if err != nil || len(data) == 1<<20 || len(data)%512 != 0 || strings.Trim(string(data), "\x00") != "" {
		return errors.New("unexpected volume archive trailer")
	}
	return nil
}
