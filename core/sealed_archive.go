package core

import (
	"archive/tar"
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// A sealed archive is the tar of one isolated workspace, encrypted as a stream:
//
//	magic | 32 random bytes | chunk | chunk | ... | last chunk
//
// The random bytes derive this file's own AES-256 key from the seal key, so a
// nonce never repeats across files. Every chunk is AES-256-GCM over at most
// sealChunkBytes with a counter nonce whose last byte marks the final chunk, and
// the header as additional data: reordering, truncating or extending the file
// fails authentication. Neither direction holds a whole file in memory.
const (
	sealMagic      = "CCSEAL1\n"
	sealSaltBytes  = 32
	sealChunkBytes = 64 << 10
	sealTagBytes   = 16

	// maxSealedBytes bounds the plaintext of one session, like the scratch
	// quota bounds a conversation's temporary directory.
	maxSealedBytes int64 = 2 << 30
	// maxSealedEntries bounds how many files one session may hold.
	maxSealedEntries = 200_000
)

var errSealedTooLarge = errors.New("the session is larger than a sealed session may be")

// SealKey is the base64url key of a sealed session. It prints, logs and
// marshals as nothing so a stray format verb cannot disclose it.
type SealKey string

func (k SealKey) String() string {
	if k == "" {
		return ""
	}
	return "[seal key]"
}

func (k SealKey) GoString() string { return k.String() }

func (k SealKey) LogValue() slog.Value { return slog.StringValue(k.String()) }

func (k SealKey) MarshalJSON() ([]byte, error) { return []byte(`""`), nil }

// bytes decodes the key: exactly 32 bytes of unpadded base64url.
func (k SealKey) bytes() ([]byte, error) {
	raw, err := base64.RawURLEncoding.Strict().DecodeString(string(k))
	if err != nil || len(raw) != 32 {
		return nil, errors.New("invalid seal key")
	}
	return raw, nil
}

// sealAEAD derives the cipher of one sealed file. The isolation key is part of
// the derivation, so a file cannot stand in for another session's.
func sealAEAD(key SealKey, salt []byte, isolationKey string) (cipher.AEAD, error) {
	raw, err := key.bytes()
	if err != nil {
		return nil, err
	}
	derived, err := hkdf.Key(sha256.New, raw, salt, "cc-connect sealed session v1\x00"+isolationKey, 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(derived)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func sealNonce(counter uint64, last bool) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[3:11], counter)
	if last {
		nonce[11] = 1
	}
	return nonce
}

type sealWriter struct {
	out     io.Writer
	aead    cipher.AEAD
	header  []byte
	buf     []byte
	counter uint64
}

func newSealWriter(out io.Writer, key SealKey, isolationKey string) (*sealWriter, error) {
	header := make([]byte, len(sealMagic)+sealSaltBytes)
	copy(header, sealMagic)
	if _, err := rand.Read(header[len(sealMagic):]); err != nil {
		return nil, err
	}
	aead, err := sealAEAD(key, header[len(sealMagic):], isolationKey)
	if err != nil {
		return nil, err
	}
	if _, err := out.Write(header); err != nil {
		return nil, err
	}
	return &sealWriter{out: out, aead: aead, header: header, buf: make([]byte, 0, sealChunkBytes)}, nil
}

func (w *sealWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		// A full buffer is only flushed once more data arrives: the last chunk
		// must be known to be the last when it is encrypted.
		if len(w.buf) == sealChunkBytes {
			if err := w.flush(false); err != nil {
				return written, err
			}
		}
		n := min(sealChunkBytes-len(w.buf), len(data))
		w.buf = append(w.buf, data[:n]...)
		data = data[n:]
		written += n
	}
	return written, nil
}

func (w *sealWriter) flush(last bool) error {
	sealed := w.aead.Seal(nil, sealNonce(w.counter, last), w.buf, w.header)
	w.counter++
	w.buf = w.buf[:0]
	_, err := w.out.Write(sealed)
	return err
}

// Close encrypts the final chunk. Without it the file does not unseal.
func (w *sealWriter) Close() error { return w.flush(true) }

type sealReader struct {
	in      *bufio.Reader
	aead    cipher.AEAD
	header  []byte
	sealed  []byte
	plain   []byte
	counter uint64
	done    bool
}

func newSealReader(in io.Reader, key SealKey, isolationKey string) (*sealReader, error) {
	header := make([]byte, len(sealMagic)+sealSaltBytes)
	if _, err := io.ReadFull(in, header); err != nil {
		return nil, fmt.Errorf("read sealed header: %w", err)
	}
	if string(header[:len(sealMagic)]) != sealMagic {
		return nil, errors.New("not a sealed session")
	}
	aead, err := sealAEAD(key, header[len(sealMagic):], isolationKey)
	if err != nil {
		return nil, err
	}
	return &sealReader{
		in: bufio.NewReaderSize(in, sealChunkBytes+sealTagBytes+1), aead: aead, header: header,
		sealed: make([]byte, sealChunkBytes+sealTagBytes),
	}, nil
}

func (r *sealReader) Read(out []byte) (int, error) {
	for len(r.plain) == 0 {
		if r.done {
			return 0, io.EOF
		}
		n, err := io.ReadFull(r.in, r.sealed)
		if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, fmt.Errorf("sealed session is truncated: %w", io.ErrUnexpectedEOF)
		}
		_, peekErr := r.in.Peek(1)
		last := peekErr != nil
		if last && !errors.Is(peekErr, io.EOF) {
			return 0, peekErr
		}
		plain, err := r.aead.Open(r.sealed[:0], sealNonce(r.counter, last), r.sealed[:n], r.header)
		if err != nil {
			return 0, errors.New("sealed session failed authentication")
		}
		r.counter++
		r.plain, r.done = plain, last
	}
	n := copy(out, r.plain)
	r.plain = r.plain[n:]
	return n, nil
}

// sealedContents says which parts of a workspace a sealed archive leaves out.
// Entries are slash-separated paths or patterns (path.Match) relative to the
// workspace. skip is rebuilt by every start; scratch is dropped only when the
// session would otherwise be too large to seal.
type sealedContents struct {
	skip    []string
	scratch []string
}

func matchesAny(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

// sealWorkspace writes workspace encrypted to dest, replacing dest only with a
// complete file.
func sealWorkspace(workspace, dest string, key SealKey, isolationKey string, contents sealedContents) (err error) {
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()

	skip := append([]string(nil), contents.skip...)
	if err := measureSealed(root, skip); errors.Is(err, errSealedTooLarge) {
		// The same rule as the scratch quota: too much temporary work is emptied,
		// the conversation itself is kept.
		skip = append(skip, contents.scratch...)
		if err := measureSealed(root, skip); err != nil {
			return err
		}
		slog.Warn("sealed session over its size limit; its scratch space was emptied", "workspace", workspace)
	} else if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dest), filepath.Base(dest)+".tmp-")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	if err = tmp.Chmod(0o600); err != nil {
		return err
	}
	buffered := bufio.NewWriterSize(tmp, 256<<10)
	sealer, err := newSealWriter(buffered, key, isolationKey)
	if err != nil {
		return err
	}
	archive := tar.NewWriter(sealer)
	if err = walkSealed(root, ".", skip, func(name string, info fs.FileInfo) error {
		return archiveEntry(root, archive, name, info)
	}); err != nil {
		return err
	}
	for _, step := range []func() error{archive.Close, sealer.Close, buffered.Flush, tmp.Sync, tmp.Close} {
		if err = step(); err != nil {
			return err
		}
	}
	return os.Rename(tmp.Name(), dest)
}

// measureSealed reports errSealedTooLarge when the archive would pass a limit.
func measureSealed(root *os.Root, skip []string) error {
	var total int64
	entries := 0
	return walkSealed(root, ".", skip, func(_ string, info fs.FileInfo) error {
		entries++
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		if total > maxSealedBytes || entries > maxSealedEntries {
			return errSealedTooLarge
		}
		return nil
	})
}

// walkSealed visits the directories, regular files and symlinks that belong in
// the archive, parents first. Directories the session made unreadable are made
// readable: their content is part of the session.
func walkSealed(root *os.Root, dir string, skip []string, visit func(string, fs.FileInfo) error) error {
	entries, err := readRootDir(root, dir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := path.Join(dir, entry.Name())
		if matchesAny(skip, name) {
			continue
		}
		info, err := root.Lstat(name)
		if err != nil {
			return err
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			if err := visit(name, info); err != nil {
				return err
			}
			if err := walkSealed(root, name, skip, visit); err != nil {
				return err
			}
		case mode.IsRegular():
			if err := visit(name, info); err != nil {
				return err
			}
		case mode&fs.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return err
			}
			// Links to the shared library and the host's login are made again by
			// the next start; anything else leading out of the workspace is not
			// part of the session.
			if !containedLink(name, target) {
				continue
			}
			if err := visit(name, info); err != nil {
				return err
			}
		}
		// Sockets, pipes and devices do not outlive their process.
	}
	return nil
}

func readRootDir(root *os.Root, dir string) ([]fs.DirEntry, error) {
	handle, err := root.Open(dir)
	if errors.Is(err, fs.ErrPermission) {
		if err = root.Chmod(dir, 0o700); err == nil {
			handle, err = root.Open(dir)
		}
	}
	if err != nil {
		return nil, err
	}
	defer handle.Close()
	return handle.ReadDir(-1)
}

// containedLink reports whether a symlink leads, by name, inside its workspace.
func containedLink(name, target string) bool {
	return target != "" && !path.IsAbs(target) && !filepath.IsAbs(target) &&
		filepath.IsLocal(filepath.FromSlash(path.Join(path.Dir(name), filepath.ToSlash(target))))
}

func archiveEntry(root *os.Root, archive *tar.Writer, name string, info fs.FileInfo) error {
	link := ""
	if info.Mode()&fs.ModeSymlink != 0 {
		var err error
		if link, err = root.Readlink(name); err != nil {
			return err
		}
	}
	header, err := tar.FileInfoHeader(info, link)
	if err != nil {
		return err
	}
	header.Name = name
	header.Format = tar.FormatPAX
	header.Uid, header.Gid, header.Uname, header.Gname = 0, 0, "", ""
	header.AccessTime, header.ChangeTime = time.Time{}, time.Time{}
	if !info.Mode().IsRegular() {
		return archive.WriteHeader(header)
	}
	file, err := root.Open(name)
	if errors.Is(err, fs.ErrPermission) {
		if err = root.Chmod(name, 0o600); err == nil {
			file, err = root.Open(name)
		}
	}
	if err != nil {
		return err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(info, opened) {
		return errors.New("a session file changed while it was sealed")
	}
	header.Size = opened.Size()
	if err := archive.WriteHeader(header); err != nil {
		return err
	}
	// A file that changed size fails here: the header promised another length.
	n, err := io.Copy(archive, file)
	if err == nil && n != header.Size {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return fmt.Errorf("a session file could not be sealed: %w", err)
	}
	return nil
}

// unsealWorkspace restores a sealed session into workspace, which must not
// exist. Nothing appears there until the whole file is authenticated.
func unsealWorkspace(sealed, workspace string, key SealKey, isolationKey string) (err error) {
	info, err := os.Lstat(sealed)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("a sealed session must be a regular file")
	}
	in, err := os.Open(sealed)
	if err != nil {
		return err
	}
	defer in.Close()
	reader, err := newSealReader(in, key, isolationKey)
	if err != nil {
		return err
	}
	staging := workspace + sealedStagingSuffix
	if err := removeSealedTree(staging); err != nil {
		return err
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = removeSealedTree(staging)
		}
	}()
	if err := extractSealed(reader, staging); err != nil {
		return err
	}
	if _, err := os.Lstat(workspace); !os.IsNotExist(err) {
		return errors.New("the session workspace already exists")
	}
	return os.Rename(staging, workspace)
}

func extractSealed(reader *sealReader, staging string) error {
	root, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer root.Close()
	archive := tar.NewReader(reader)
	var total int64
	for entries := 0; ; entries++ {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		total += header.Size
		if entries >= maxSealedEntries || total > maxSealedBytes {
			return errSealedTooLarge
		}
		name := path.Clean(strings.TrimSuffix(header.Name, "/"))
		if name == "." || !fs.ValidPath(name) || !filepath.IsLocal(filepath.FromSlash(name)) {
			return errors.New("a sealed session holds a path outside its workspace")
		}
		if err := extractEntry(root, archive, header, name); err != nil {
			return err
		}
	}
	// Read to the authenticated end: what follows the archive must be empty.
	rest, err := io.Copy(io.Discard, reader)
	if err != nil {
		return err
	}
	if rest != 0 {
		return errors.New("a sealed session holds trailing data")
	}
	return nil
}

func extractEntry(root *os.Root, archive *tar.Reader, header *tar.Header, name string) error {
	mode := header.FileInfo().Mode().Perm()
	switch header.Typeflag {
	case tar.TypeDir:
		if err := root.Mkdir(name, mode|0o700); err != nil {
			return err
		}
	case tar.TypeReg:
		file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode|0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(file, archive)
		if closeErr := file.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		return root.Chtimes(name, header.ModTime, header.ModTime)
	case tar.TypeSymlink:
		if !containedLink(name, header.Linkname) {
			return errors.New("a sealed session holds a link outside its workspace")
		}
		return root.Symlink(header.Linkname, name)
	default:
		return errors.New("a sealed session holds an unexpected entry")
	}
	return nil
}

// removeSealedTree deletes a directory and everything in it, including what the
// session made read-only. A symlink is removed as a link, never followed.
func removeSealedTree(dir string) error {
	if err := os.RemoveAll(dir); err == nil {
		return nil
	}
	_ = filepath.WalkDir(dir, func(name string, entry fs.DirEntry, err error) error {
		if entry != nil && entry.IsDir() {
			_ = os.Chmod(name, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
