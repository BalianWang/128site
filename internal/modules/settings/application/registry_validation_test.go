package settingsapp

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/dujiao-next/internal/shared/jsonmap"
)

func TestRegistryNormalizesRegisteredKeysAndPassesUnknownValuesThrough(t *testing.T) {
	registry, err := NewRegistry(
		Definition{
			Key: "site_config",
			Normalize: func(value jsonmap.JSON) jsonmap.JSON {
				return jsonmap.JSON{"normalized": value["raw"]}
			},
		},
	)
	if err != nil {
		t.Fatalf("create registry: %v", err)
	}

	registered := jsonmap.JSON{"raw": "value"}
	if got := registry.Normalize("site_config", registered); !reflect.DeepEqual(got, jsonmap.JSON{"normalized": "value"}) {
		t.Fatalf("registered normalization mismatch: %#v", got)
	}

	unknown := jsonmap.JSON{"keep": "unchanged"}
	if got := registry.Normalize("custom_config", unknown); !reflect.DeepEqual(got, unknown) {
		t.Fatalf("unknown settings must pass through unchanged: %#v", got)
	}
}

func TestRegistryRejectsInvalidDefinitions(t *testing.T) {
	tests := []struct {
		name        string
		definitions []Definition
		wantError   string
	}{
		{
			name: "empty key",
			definitions: []Definition{{
				Normalize: func(value jsonmap.JSON) jsonmap.JSON { return value },
			}},
			wantError: "key",
		},
		{
			name: "surrounding whitespace",
			definitions: []Definition{{
				Key:       " site_config ",
				Normalize: func(value jsonmap.JSON) jsonmap.JSON { return value },
			}},
			wantError: "whitespace",
		},
		{
			name: "missing capabilities",
			definitions: []Definition{{
				Key: "site_config",
			}},
			wantError: "capability",
		},
		{
			name: "duplicate key",
			definitions: []Definition{
				{Key: "site_config", Normalize: func(value jsonmap.JSON) jsonmap.JSON { return value }},
				{Key: "site_config", Normalize: func(value jsonmap.JSON) jsonmap.JSON { return value }},
			},
			wantError: "duplicate",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewRegistry(test.definitions...)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("expected error containing %q, got %v", test.wantError, err)
			}
		})
	}
}

func TestRegistrySupportsEffectOnlyDefinitionsAndReturnsDetachedEffects(t *testing.T) {
	declaredEffects := []Effect{EffectInvalidatePublicConfigCache}
	registry := MustNewRegistry(Definition{
		Key:     "wallet_config",
		Effects: declaredEffects,
	})
	declaredEffects[0] = Effect("mutated_after_construction")
	input := jsonmap.JSON{"wallet_only_payment": true}

	if got := registry.Normalize("wallet_config", input); !reflect.DeepEqual(got, input) {
		t.Fatalf("effect-only definition must pass values through: %#v", got)
	}

	effects := registry.Effects("wallet_config")
	if !reflect.DeepEqual(effects, []Effect{EffectInvalidatePublicConfigCache}) {
		t.Fatalf("effects mismatch: %#v", effects)
	}
	effects[0] = Effect("mutated")
	if got := registry.Effects("wallet_config"); !reflect.DeepEqual(got, []Effect{EffectInvalidatePublicConfigCache}) {
		t.Fatalf("registry effects leaked mutable state: %#v", got)
	}
	if got := registry.Effects("unknown_config"); got != nil {
		t.Fatalf("unknown setting must not emit effects: %#v", got)
	}
}

func TestRegistryRejectsInvalidEffects(t *testing.T) {
	identity := func(value jsonmap.JSON) jsonmap.JSON { return value }
	tests := []struct {
		name       string
		definition Definition
		wantError  string
	}{
		{
			name: "empty effect",
			definition: Definition{
				Key:       "site_config",
				Normalize: identity,
				Effects:   []Effect{""},
			},
			wantError: "empty effect",
		},
		{
			name: "duplicate effect",
			definition: Definition{
				Key:       "site_config",
				Normalize: identity,
				Effects: []Effect{
					EffectInvalidatePublicConfigCache,
					EffectInvalidatePublicConfigCache,
				},
			},
			wantError: "duplicate effect",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := NewRegistry(test.definition)
			if err == nil || !strings.Contains(err.Error(), test.wantError) {
				t.Fatalf("expected error containing %q, got %v", test.wantError, err)
			}
		})
	}
}

func TestRegistryKeysAreSortedAndDetached(t *testing.T) {
	identity := func(value jsonmap.JSON) jsonmap.JSON { return value }
	registry := MustNewRegistry(
		Definition{Key: "zeta", Normalize: identity},
		Definition{Key: "alpha", Normalize: identity},
	)

	keys := registry.Keys()
	if !reflect.DeepEqual(keys, []string{"alpha", "zeta"}) {
		t.Fatalf("sorted keys mismatch: %#v", keys)
	}
	keys[0] = "mutated"
	if got := registry.Keys(); !reflect.DeepEqual(got, []string{"alpha", "zeta"}) {
		t.Fatalf("registry keys leaked mutable state: %#v", got)
	}
}

// TestServiceMutateDelegatesAtomicUpdate 锁定 Mutate 委托口径：fn 在仓储锁内读改写，
// 拿到 found 区分"行不存在"与"值为 null"；fn 返回错误时整体回滚，原行不得被改动。
func TestServiceMutateDelegatesAtomicUpdate(t *testing.T) {
	repo := newMockSettingRepo()
	repo.store["custom_key"] = jsonmap.JSON{"open": false, "streak": jsonmap.JSON{"40022": 3}}
	svc := NewService(repo)

	got, err := svc.Mutate("custom_key", func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		if !found {
			t.Fatal("found must be true when the row exists")
		}
		current["open"] = true
		return current, nil
	})
	if err != nil {
		t.Fatalf("mutate: %v", err)
	}
	if got["open"] != true {
		t.Fatalf("mutated value mismatch: %#v", got)
	}
	stored := repo.store["custom_key"]
	if stored["open"] != true {
		t.Fatalf("stored row not updated: %#v", stored)
	}

	if _, err := svc.Mutate("custom_key", func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		current["open"] = false
		current["streak"] = jsonmap.JSON{}
		return nil, errors.New("rollback requested")
	}); err == nil {
		t.Fatal("fn error must propagate")
	}
	stored = repo.store["custom_key"]
	if stored["open"] != true {
		t.Fatalf("fn error rolled back but row was mutated: %#v", stored)
	}
	if streak, _ := stored["streak"].(jsonmap.JSON); streak["40022"] != 3 {
		t.Fatalf("fn in-place mutation leaked into stored row: %#v", stored)
	}

	// 行不存在时 found=false，fn 返回的新值落库。
	got, err = svc.Mutate("absent_key", func(current jsonmap.JSON, found bool) (jsonmap.JSON, error) {
		if found {
			t.Fatal("found must be false for absent row")
		}
		return jsonmap.JSON{"open": false}, nil
	})
	if err != nil {
		t.Fatalf("mutate absent: %v", err)
	}
	if repo.store["absent_key"] == nil {
		t.Fatal("absent row must be created by Mutate")
	}
	if !reflect.DeepEqual(got, jsonmap.JSON{"open": false}) {
		t.Fatalf("absent mutate mismatch: %#v", got)
	}
}
