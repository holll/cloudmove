package transfer

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/holll/cloudmove/internal/drive"
)

func hasHash(f drive.File) bool {
	for alg, h := range f.Hashes {
		if validHash(alg, h) {
			return true
		}
	}
	return false
}

func validHash(alg, h string) bool {
	if alg != "sha1" && alg != "md5" && alg != "gcid" {
		return false
	}
	length := 40
	if alg == "md5" {
		length = 32
	}
	if len(h) != length {
		return false
	}
	_, err := hex.DecodeString(h)
	return err == nil
}

func matches(f drive.File, sums map[string]string) bool {
	if !hasHash(f) {
		return false
	}
	for alg, h := range sums {
		if v := f.Hashes[alg]; v != "" && !strings.EqualFold(v, h) {
			return false
		}
	}
	return true
}

// GCID is the SHA1 of binary SHA1 digests of size-dependent blocks. Compute
// all three digests in a single local pass regardless of the account pair.
func digest(ctx context.Context, p string, size int64) (map[string]string, error) {
	fi, err := os.Lstat(p)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() || fi.Size() != size {
		return nil, errors.New("缓存不是普通文件或大小不符")
	}
	r, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	md, sha, gcid := md5.New(), sha1.New(), sha1.New()
	block := int64(256 << 10)
	for size > 512*block && block < 2<<20 {
		block *= 2
	}
	buf := make([]byte, min(size, block))
	for left := size; left > 0; {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		chunk := buf[:min(left, block)]
		if _, err = io.ReadFull(r, chunk); err != nil {
			return nil, err
		}
		md.Write(chunk)
		sha.Write(chunk)
		h := sha1.Sum(chunk)
		gcid.Write(h[:])
		left -= int64(len(chunk))
	}
	return map[string]string{"sha1": hex.EncodeToString(sha.Sum(nil)), "gcid": hex.EncodeToString(gcid.Sum(nil)), "md5": hex.EncodeToString(md.Sum(nil))}, nil
}

func checkSpace(dir string, size int64) error {
	free, err := diskFree(dir)
	if err != nil {
		return err
	}
	if free < uint64(size)+(256<<20) {
		return errors.New("缓存空间不足，需容纳完整文件并预留 256 MiB")
	}
	return nil
}
