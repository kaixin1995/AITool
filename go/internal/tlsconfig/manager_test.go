package tlsconfig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSelfSignedPair(t *testing.T, certPath, keyPath, cn string, validDays int) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Duration(validDays) * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestManagerHotReloadAndRollback(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, FileName)
	certPath := filepath.Join(dir, "fullchain.pem")
	keyPath := filepath.Join(dir, "privkey.pem")
	writeSelfSignedPair(t, certPath, keyPath, "v1.example.com", 30)

	mgr, err := NewManager(cfgPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := mgr.CurrentSettings().Mode; got != ModeHTTP {
		t.Fatalf("default mode want %q got %q", ModeHTTP, got)
	}

	mgr.SetHooks(nil, func() (bool, string, int) {
		return mgr.CurrentSettings().Mode == ModeHTTPS, ":5029", 5029
	})

	// 1. 启用单端口 HTTPS + 域名绑定（含通配符）
	st, err := mgr.Update(Settings{
		Mode:         ModeHTTPS,
		Domains:      "https://V1.Example.com:5029, *.sub.example.com",
		StrictDomain: true,
		CertFile:     certPath,
		KeyFile:      keyPath,
	})
	if err != nil {
		t.Fatalf("Update https failed: %v", err)
	}
	if !st.Cert.Loaded || st.Cert.Subject != "v1.example.com" || st.Settings.Domains != "v1.example.com, *.sub.example.com" {
		t.Fatalf("unexpected TLS status: %+v", st)
	}
	if st.ActiveScheme != ModeHTTPS || st.EntryURL != "https://v1.example.com:5029" || st.ListenPort != 5029 {
		t.Fatalf("unexpected entry URL metadata: %+v", st)
	}
	if !mgr.IsHostAllowed("v1.example.com:5029") || !mgr.IsHostAllowed("api.sub.example.com:5029") ||
		mgr.IsHostAllowed("a.b.sub.example.com") || mgr.IsHostAllowed("1.2.3.4:5029") {
		t.Fatalf("StrictDomain / wildcard check failed")
	}

	// 2. 模拟定时任务续期替换证书 -> 热重载切换为新证书
	writeSelfSignedPair(t, certPath, keyPath, "v2.example.com", 90)
	mgr.checkAndReloadIfChanged()
	c, err := mgr.GetCertificate(nil)
	if err != nil || c == nil || c.Leaf == nil || c.Leaf.Subject.CommonName != "v2.example.com" {
		t.Fatalf("expected hot-reloaded v2 cert, got err=%v cert=%+v", err, c)
	}

	// 3. 模拟续期只写了一半（私钥损坏）-> 保留旧有效证书不中断
	_ = os.WriteFile(keyPath, []byte("half-written-key"), 0o600)
	mgr.checkAndReloadIfChanged()
	c2, err := mgr.GetCertificate(nil)
	if err != nil || c2 == nil || c2.Leaf.Subject.CommonName != "v2.example.com" {
		t.Fatalf("expected old v2 cert preserved on broken reload, got err=%v", err)
	}

	// 4. 模拟宿主 apply 失败 -> 自动回滚配置
	writeSelfSignedPair(t, certPath, keyPath, "v2.example.com", 90)
	mgr.SetHooks(func(next Settings) error {
		if next.Mode == ModeHTTP {
			return errors.New("apply rejected")
		}
		return nil
	}, func() (bool, string, int) {
		return mgr.CurrentSettings().Mode == ModeHTTPS, ":443", 443
	})
	if _, err := mgr.Update(Settings{Mode: ModeHTTP}); err == nil {
		t.Fatalf("expected apply failure error")
	}
	if got := mgr.CurrentSettings().Mode; got != ModeHTTPS {
		t.Fatalf("expected rollback to https, got %q", got)
	}
	// 443 端口自动省略端口号
	if got := BuildEntryURL(ModeHTTPS, "v2.example.com", 443); got != "https://v2.example.com" {
		t.Fatalf("unexpected 443 entry URL: %q", got)
	}
	if got := BuildEntryURL(ModeHTTP, "v2.example.com", 80); got != "http://v2.example.com" {
		t.Fatalf("unexpected 80 entry URL: %q", got)
	}
}
