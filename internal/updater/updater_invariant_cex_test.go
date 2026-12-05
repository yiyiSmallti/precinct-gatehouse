//go:build invariants_cex

package updater

// 反例测试：在当前代码上应当失败。
// 运行：go test -tags invariants_cex -run InvariantCEX -count=1 ./internal/updater/

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"testing"
)

// CEX-U1：SemVer 2.0 §11 要求数字预发布标识符按数值比较。超过 int 范围的数字段被 parseNonNegInt 判为“非数字”，
// 退化成字典序比较，于是 rc.100000000000000000000 < rc.99999999999999999999。
func TestInvariantCEX_PrereleaseNumericOverflowOrder(t *testing.T) {
	a := "1.0.0-rc.100000000000000000000"
	b := "1.0.0-rc.99999999999999999999"
	c, ok := CompareVersions(a, b)
	if !ok || c != 1 {
		t.Fatalf("INV-U-10 violated: CompareVersions(%q, %q) = (%d,%v), SemVer numeric ordering requires 1", a, b, c, ok)
	}
}

// CEX-U2：签名只覆盖 SHA256SUMS（即“二进制哈希 + 文件名”），版本号来自未签名的 RELEASE_META（缺省时来自 release tag）。
// 攻击者拿一个旧的、合法签名的发行包，把 RELEASE_META.version 改成 v9.9.9（或删掉 RELEASE_META、改发 tag v9.9.9），
// require_signature=true 的 GitHub 源仍会下载成功、Signed=true、Version=v9.9.9，后台 auto-apply 判定为可升级 -> 降级到旧二进制。
func TestInvariantCEX_SignedArtifactVersionNotAuthenticated(t *testing.T) {
	pubStr, privStr, _ := GenerateKeypair()
	pub, _ := ParsePublicKey(pubStr)
	priv, _ := ParsePrivateKey(privStr)
	binName := binaryFilename()
	oldBin := []byte("gatehouse-v0.1.0-known-vulnerable") // 维护者当年合法签名发布的旧版本
	sum := sha256.Sum256(oldBin)
	binHex := hex.EncodeToString(sum[:])
	sums := []byte(binHex + "  " + binName + "\n")
	sig := []byte(SignBytes(priv, sums) + "\n") // 旧版本的真实签名，原样重放
	forgedMeta, _ := json.Marshal(ReleaseMeta{Version: "v9.9.9", BinarySHA256: binHex, Signed: true})
	tarBytes := buildTestTar(t, true, map[string][]byte{
		binName: oldBin, "SHA256SUMS": sums, "RELEASE_META": forgedMeta, "SIGNATURE": sig,
	})
	assetName := fmt.Sprintf("gatehouse_v9.9.9_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	var api *httptest.Server
	api = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r/releases/latest":
			_ = json.NewEncoder(w).Encode(ghRelease{TagName: "v9.9.9", Assets: []ghAsset{{ID: 1, Name: assetName, URL: api.URL + "/assets/1", BrowserDownloadURL: api.URL + "/dl"}}})
		case "/assets/1", "/dl":
			_, _ = w.Write(tarBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	src := &GitHubSource{Repo: "o/r", APIURL: api.URL, HTTPClient: NewHTTPClient(0, nil), PubKey: pub, RequireSig: true}
	art, err := src.Download(context.Background(), t.TempDir())
	if err != nil {
		t.Logf("download rejected (desired): %v", err)
		return
	}
	current := "v1.2.0"
	if art.Verified.Signed && isUpdateAvailable("github", art.Version, art.Remote.Digest, current, "") {
		t.Fatalf("INV-U-11 violated: replayed v0.1.0 binary accepted as signed update %q over current %s (binary sha %s); version is not covered by the signature",
			art.Version, current, art.Verified.BinarySHA256[:12])
	}
}
