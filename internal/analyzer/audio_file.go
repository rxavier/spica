package analyzer

import (
	"archive/tar"
	"compress/gzip"
	"io"
	"os"
	"path/filepath"
	"strings"
)

func extractTarGz(archive, dir string) error {
	f, err := os.Open(archive)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	root := filepath.Clean(dir) + string(os.PathSeparator)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		clean := filepath.Clean(hdr.Name)
		if clean == "." || strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		target := filepath.Join(dir, clean)
		if !strings.HasPrefix(filepath.Clean(target)+string(os.PathSeparator), root) {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				return err
			}
			if err := out.Close(); err != nil {
				return err
			}
		}
	}
	return nil
}

// ID3Payload returns (offset, next four bytes) after an ID3v2 tag.
func ID3Payload(path string) (int64, []byte, bool) {
	fh, err := os.Open(path)
	if err != nil {
		return 0, nil, false
	}
	defer fh.Close()
	head := make([]byte, 10)
	if _, err := io.ReadFull(fh, head); err != nil || string(head[:3]) != "ID3" {
		return 0, nil, false
	}
	size := int64(head[6])<<21 | int64(head[7])<<14 | int64(head[8])<<7 | int64(head[9])
	offset := int64(10) + size
	if head[5]&0x10 != 0 {
		offset += 10
	}
	if _, err := fh.Seek(offset, io.SeekStart); err != nil {
		return 0, nil, false
	}
	magic := make([]byte, 4)
	n, _ := fh.Read(magic)
	return offset, magic[:n], true
}

func copyFrom(source string, offset int64, target string) (string, error) {
	src, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst, err := os.Create(target)
	if err != nil {
		return "", err
	}
	if _, err := src.Seek(offset, io.SeekStart); err != nil {
		dst.Close()
		return "", err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return "", err
	}
	if err := dst.Close(); err != nil {
		return "", err
	}
	return target, nil
}

func SniffSuffix(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	head := make([]byte, 12)
	n, _ := f.Read(head)
	head = head[:n]
	if len(head) >= 4 {
		if string(head[:4]) == "fLaC" {
			return ".flac"
		}
		if string(head[:4]) == "OggS" {
			return ".ogg"
		}
		if len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE" {
			return ".wav"
		}
		if len(head) >= 8 && string(head[4:8]) == "ftyp" {
			return ".m4a"
		}
		if string(head[:4]) == "MAC " {
			return ".ape"
		}
		if string(head[:4]) == "FORM" {
			return ".aiff"
		}
		if string(head[:4]) == "wvpk" {
			return ".wv"
		}
	}
	if len(head) >= 3 && string(head[:3]) == "ID3" {
		return ".mp3"
	}
	if len(head) >= 2 && head[0] == 0xFF && head[1]&0xE0 == 0xE0 {
		return ".mp3"
	}
	return ""
}

// PrepareAudio names the temp file so the extractor can guess the demuxer,
// stripping a stray ID3v2 tag in front of a FLAC/Ogg stream.
func PrepareAudio(path, suffix string) (string, error) {
	if offset, magic, ok := ID3Payload(path); ok {
		stripped := ""
		if string(magic) == "fLaC" {
			stripped = ".flac"
		} else if string(magic) == "OggS" {
			stripped = ".ogg"
		}
		info, err := os.Stat(path)
		if stripped != "" && err == nil && offset > 0 && offset < info.Size() {
			target := strings.TrimSuffix(path, filepath.Ext(path)) + ".clean" + stripped
			if filepath.Base(path) == "track"+stripped {
				target = strings.TrimSuffix(path, filepath.Ext(path)) + ".clean" + stripped
			}
			return copyFrom(path, offset, target)
		}
		if suffix == "" {
			target := strings.TrimSuffix(path, filepath.Ext(path)) + ".mp3"
			if err := os.Rename(path, target); err != nil {
				return "", err
			}
			return target, nil
		}
	}
	ext := suffix
	if ext == "" {
		ext = SniffSuffix(path)
	}
	if ext != "" {
		target := strings.TrimSuffix(path, filepath.Ext(path)) + "." + strings.TrimLeft(ext, ".")
		if target == path {
			return path, nil
		}
		if err := os.Rename(path, target); err != nil {
			return "", err
		}
		return target, nil
	}
	return path, nil
}
