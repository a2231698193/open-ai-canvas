package oauthserver

import (
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestVerifyPKCEOnlyAcceptsS256(t *testing.T) {
	verifier := "0123456789abcdefghijklmnopqrstuvwxyzABCDEFG"
	challenge := challengeFor(verifier)
	if !VerifyPKCE(verifier, challenge, "S256") {
		t.Fatal("正确 verifier 应通过校验")
	}
	if VerifyPKCE("wrong-verifier", challenge, "S256") {
		t.Fatal("错误 verifier 不应通过校验")
	}
	if VerifyPKCE(verifier, verifier, "plain") {
		t.Fatal("plain 模式必须被拒绝")
	}
	if VerifyPKCE("", challenge, "S256") {
		t.Fatal("空 verifier 必须被拒绝")
	}
}

func TestNormalizeScopesDefaultsToReadAndRejectsUnknown(t *testing.T) {
	scope, err := NormalizeScopes("")
	if err != nil || scope != ScopeRead {
		t.Fatalf("空 scope 应默认只读，实际 %q err=%v", scope, err)
	}
	scope, err = NormalizeScopes("canvas.read canvas.read canvas.write")
	if err != nil || scope != "canvas.read canvas.write" {
		t.Fatalf("重复 scope 应去重保序，实际 %q err=%v", scope, err)
	}
	if _, err := NormalizeScopes("canvas.admin"); err == nil {
		t.Fatal("未知 scope 必须被拒绝")
	}
}

func TestHasScope(t *testing.T) {
	granted := "canvas.read canvas.generate"
	if !HasScope(granted, ScopeRead) || !HasScope(granted, ScopeGenerate) {
		t.Fatal("已授予的 scope 应命中")
	}
	if HasScope(granted, ScopeWrite) {
		t.Fatal("未授予的 scope 不应命中")
	}
	if !HasScope("", "") {
		t.Fatal("空需求应视为通过")
	}
}

func TestSecretIsUniqueAndHashed(t *testing.T) {
	plain, hash, err := Secret()
	if err != nil {
		t.Fatal(err)
	}
	if plain == "" || hash == "" || plain == hash {
		t.Fatalf("明文与哈希都必须非空且不同：plain=%q hash=%q", plain, hash)
	}
	if Hash(plain) != hash {
		t.Fatal("哈希必须可复现")
	}
	other, _, err := Secret()
	if err != nil {
		t.Fatal(err)
	}
	if other == plain {
		t.Fatal("两次生成的凭证不应相同")
	}
}
