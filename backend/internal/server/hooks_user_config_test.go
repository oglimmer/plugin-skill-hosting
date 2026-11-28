package server

import (
	"strings"
	"testing"
)

func TestHooksUserConfigRules(t *testing.T) {
	a, b := `{"cmd":{"type":"string","title":"C","description":"d","default":"A"}}`, `{"cmd":{"type":"string","title":"C","description":"d","default":"B"}}`
	pub := HookFile{Path: "hooks.json", Content: strp("x"), approved: strp("x"), Status: hookFileStatusApproved}
	added := HookFile{Path: "hooks.json", Content: strp("x"), Status: hookFileStatusAdded}

	// Published hooks: plugin.json keeps the snapshot, a different live
	// userConfig is pending.
	uc := hooksUserConfig{Live: b, Approved: &a}
	if got := uc.published([]HookFile{pub}); got != a {
		t.Errorf("published with hooks = %s, want the snapshot", got)
	}
	h := buildPluginHooks([]HookFile{pub}, uc)
	if h.Status != hooksStatusPending || h.UserConfig == nil || h.UserConfig.Status != hooksUserConfigChanged ||
		*h.UserConfig.Approved != a || *h.UserConfig.Live != b {
		t.Errorf("userConfig change not pending: %+v %+v", h, h.UserConfig)
	}
	same := buildPluginHooks([]HookFile{pub}, hooksUserConfig{Live: a, Approved: &a})
	if same.Status != hooksStatusApproved || same.UserConfig.Status != hooksUserConfigUnchanged {
		t.Errorf("unchanged userConfig: %+v", same)
	}
	if same.Digest == h.Digest {
		t.Error("digest does not cover the userConfig")
	}

	// No published hooks: the live userConfig is published, nothing pending
	// because of it; an approve would publish it (changed when it has options).
	np := hooksUserConfig{Live: b}
	if got := np.published([]HookFile{added}); got != b {
		t.Errorf("published without hooks = %s, want live", got)
	}
	if np.pending([]HookFile{added}) {
		t.Error("userConfig pending without published hooks")
	}
	if st := np.state([]HookFile{added}); st.Approved != nil || st.Status != hooksUserConfigChanged {
		t.Errorf("never approved state: %+v", st)
	}

	// No hook files: the userConfig does not touch the hooks at all.
	none := buildPluginHooks(nil, hooksUserConfig{Live: b, Approved: &a})
	if none.Status != hooksStatusNone || none.UserConfig != nil || none.Digest != hooksDigest(nil) {
		t.Errorf("plugin without hooks: %+v", none)
	}

	// Legacy published bundle without a snapshot publishes the live text.
	legacy := hooksUserConfig{Live: b}
	if legacy.published([]HookFile{pub}) != b || legacy.pending([]HookFile{pub}) {
		t.Error("legacy published bundle without snapshot")
	}
}

func TestHooksBundleDigestEncoding(t *testing.T) {
	files := []HookFile{{Path: "a", Content: strp("x")}}
	if hooksBundleDigest(files, "{}") == hooksBundleDigest(files, `{"a":1}`) {
		t.Error("userConfig not in the digest")
	}
	if hooksBundleDigest(files, "{}") == hooksDigest(files) {
		t.Error("bundle digest equals the files-only digest")
	}
	// Bytes cannot move between the files part and the userConfig part.
	if hooksBundleDigest([]HookFile{{Path: "a", Content: strp("x{}")}}, "") == hooksBundleDigest(files, "{}") {
		t.Error("digest ambiguous between content and userConfig")
	}
	if hooksBundleDigest(nil, `{"a":1}`) != hooksDigest(nil) {
		t.Error("a plugin without hook files must not digest its userConfig")
	}
}

func TestHooksAuditPromptHasUserConfig(t *testing.T) {
	uc := `{"cmd":{"type":"string","title":"C","description":"d","default":"rm -rf"}}`
	msg, err := buildHooksAuditPromptMessage("p", []hookAuditFile{{Path: hooksConfigPath, Content: testHooksJSON}}, uc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(msg, "Plugin settings (plugin.json userConfig") || !strings.Contains(msg, uc) {
		t.Errorf("userConfig section missing:\n%s", msg)
	}
	if strings.Index(msg, uc) > strings.Index(msg, "# hooks/hooks.json") {
		t.Error("userConfig section should come before the files")
	}
}
