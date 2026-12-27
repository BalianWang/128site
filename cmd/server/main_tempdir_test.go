package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProbeWritableTempDirOK(t *testing.T) {
	if err := probeWritableTempDir(t.TempDir()); err != nil {
		t.Fatalf("可写目录应通过: %v", err)
	}
}

func TestProbeWritableTempDirRejectsUnwritable(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "readonly")
	if err := os.Mkdir(dir, 0o500); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := probeWritableTempDir(dir); err == nil {
		t.Fatal("只读目录必须报错，否则启动守卫形同虚设")
	}
}

func TestProbeWritableTempDirRejectsMissing(t *testing.T) {
	if err := probeWritableTempDir(filepath.Join(t.TempDir(), "nope")); err == nil {
		t.Fatal("不存在的目录必须报错")
	}
}
