package server

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io/fs"
	"testing"
	"testing/fstest"
)

// 发布构建把快照逐文件 gzip；读取时解压，未压缩的占位文件照常可读，缺失仍是 not exist。
func TestReadSnapshotFileGunzips(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte("package main\n")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	filesystem := fstest.MapFS{
		"_snapshot/README.md":          {Data: []byte("placeholder")},
		"_snapshot/backend/main.go.gz": {Data: compressed.Bytes()},
	}
	for name, want := range map[string]string{"backend/main.go": "package main\n", "README.md": "placeholder"} {
		content, err := readSnapshotFile(filesystem, name)
		if err != nil || string(content) != want {
			t.Fatalf("%s = %q, %v; want %q", name, content, err, want)
		}
	}
	if _, err := readSnapshotFile(filesystem, "backend/missing.go"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: %v, want not exist", err)
	}
}
