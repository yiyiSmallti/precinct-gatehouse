package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// INV-K5：负的 --ttl 不能生成永不过期的 key。拒绝发生在读配置之前，所以这里给一个不存在的配置路径也不会走到建库。
func TestApikeyNegativeTTLRejected(t *testing.T) {
	cfg := filepath.Join(t.TempDir(), "missing.yaml")
	for _, args := range [][]string{
		{"create", "--config", cfg, "--name", "ops", "--ttl", "-1h"},
		{"import", "--config", cfg, "--name", "ops", "--ttl", "-1h"},
		{"update", "--config", cfg, "--ttl", "-30m", "k1"},
	} {
		err := apikeyCmd(args)
		if err == nil || !strings.Contains(err.Error(), "--ttl must be >= 0") {
			t.Errorf("apikey %s: want --ttl rejection, got %v", args[0], err)
		}
	}
}
