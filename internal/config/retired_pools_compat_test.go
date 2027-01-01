package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoadToleratesRetiredPoolsFromProductionConfig verifies that an existing
// production config.json carrying disabled switches, top-level blocks, and
// stale account/clientKey rows for the five retired pools (liner, telnyx, x50,
// altapi, perch) loads cleanly under strict DisallowUnknownFields decoding and
// drops only the retired entries without harming active pools.
func TestLoadToleratesRetiredPoolsFromProductionConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
  "version": 1,
  "revision": 7415,
  "poolSwitches": {
    "altapi": false,
    "liner": false,
    "perch": false,
    "telnyx": false,
    "x50": false,
    "opencode-go": true,
    "factory": false
  },
  "upstream": {
    "runtimeBase": "https://amr-link.open-design.ai/v1",
    "controlBase": "https://amr-api.open-design.ai",
    "riverBase": "https://api.river.ai/v1",
    "ollamaBase": "https://ollama.com/v1",
    "modalBase": "https://inference.us-west.modal.direct/v1",
    "perchBase": "https://app.perchai.app",
    "perchWebBase": "https://chat.perchai.app"
  },
  "perch": {"appUrl": "https://app.perchai.app", "logRetentionDays": 7},
  "perchErrorRules": [],
  "perchRetryRules": [],
  "altapi": {"baseUrl": "https://altapi.ai/v1", "quotaPerUnit": 500000},
  "altapiErrorRules": [],
  "altapiRetryRules": [],
  "x50": {"baseUrl": "https://api.50x.ai/v1"},
  "x50ErrorRules": [],
  "x50RetryRules": [],
  "clientKeys": [
    {
      "id": "ck_altapi",
      "name": "old-altapi",
      "group": "altapi",
      "provider": "altapi",
      "keyHash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
      "enabled": true
    },
    {
      "id": "ck_perch",
      "name": "old-perch",
      "group": "perch",
      "provider": "perch",
      "keyHash": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
      "enabled": true
    },
    {
      "id": "ck_mistral",
      "name": "live-mistral",
      "group": "mistral",
      "provider": "mistral",
      "keyHash": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc",
      "enabled": true
    }
  ],
  "importKeys": [
    {
      "id": "ik_perch",
      "name": "old-import",
      "group": "perch",
      "provider": "perch",
      "keyHash": "dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd",
      "enabled": true
    }
  ],
  "accounts": [
    {
      "id": "acc_perch_1",
      "name": "old-perch",
      "group": "perch",
      "provider": "perch",
      "runtimeKey": "perch-session:user-123",
      "perchUserId": "user-123",
      "perchPlan": "pro",
      "perchQuotaPt": 1000,
      "perchTags": ["legacy"],
      "perchRefreshFailed": false,
      "perchLastError": "",
      "enabled": true
    },
    {
      "id": "acc_x50_1",
      "name": "old-x50",
      "group": "x50",
      "provider": "x50",
      "runtimeKey": "sk-50x-legacytoken12345",
      "enabled": true
    },
    {
      "id": "acc_mistral_1",
      "name": "live-mistral",
      "group": "mistral",
      "provider": "mistral",
      "runtimeKey": "mstrl_livekey12345678",
      "enabled": true
    }
  ],
  "viewers": [
    {
      "id": "vw_1",
      "username": "ops",
      "passwordHash": "deadbeef",
      "enabled": true,
      "pools": ["mistral", "perch", "altapi", "x50"],
      "pages": ["requests"]
    }
  ]
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed on legacy production config: %v", err)
	}
	c := store.Get()
	if len(c.Accounts) != 1 || c.Accounts[0].ID != "acc_mistral_1" {
		t.Fatalf("unexpected accounts after load: %+v", c.Accounts)
	}
	if len(c.ClientKeys) != 1 || c.ClientKeys[0].ID != "ck_mistral" {
		t.Fatalf("unexpected clientKeys after load: %+v", c.ClientKeys)
	}
	if len(c.ImportKeys) != 0 {
		t.Fatalf("unexpected importKeys after load: %+v", c.ImportKeys)
	}
	if len(c.Viewers) != 1 || len(c.Viewers[0].Pools) != 1 || c.Viewers[0].Pools[0] != ProviderMistral {
		t.Fatalf("unexpected viewer pools: %+v", c.Viewers)
	}
	if c.PoolEnabled(ProviderFactory) || !c.PoolEnabled(ProviderOpenCodeGo) {
		t.Fatalf("active pool switches disturbed: %+v", c.PoolSwitches)
	}
	for _, retired := range []string{"liner", "telnyx", "x50", "altapi", "perch"} {
		if _, ok := c.PoolSwitches[retired]; ok {
			t.Fatalf("retired pool %q remained in PoolSwitches", retired)
		}
	}
}
