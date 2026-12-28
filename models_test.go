package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kayushkin/llm-bridge/msg"
)

const catalogForTest = `{"models":[
 {"slug":"second","display_name":"Second","visibility":"list","priority":5,"context_window":500000,"default_reasoning_level":"low",
  "supported_reasoning_levels":[{"effort":"low","description":"Fast"},{"effort":"ultra","description":"Delegates"}]},
 {"slug":"for-codex-itself","display_name":"Reviewer","visibility":"hide","priority":2,"supported_reasoning_levels":[]},
 {"slug":"first","display_name":"First","description":"The best one","visibility":"list","priority":1,"context_window":272000,"default_reasoning_level":"medium",
  "supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"persistent","description":"Keeps working"}]}
]}`

func TestModelListKeepsWhatCodexListsInItsOrder(t *testing.T) {
	list, err := modelListOfCatalog([]byte(catalogForTest), "9.8.7")
	if err != nil {
		t.Fatal(err)
	}
	if list.Harness != msg.HarnessCodex || list.ProgramVersion != "9.8.7" || len(list.Models) != 2 {
		t.Fatalf("list = %+v; want codex 9.8.7 with its two listed models", list)
	}
	first, second := list.Models[0], list.Models[1]
	if first.ID != "first" || first.Name != "First" || first.DefaultEffort != "medium" || first.ContextWindow != 272000 {
		t.Errorf("first = %+v", first)
	}
	if !first.SupportsPersistent || len(first.Efforts) != 2 || first.TakesEffort(msg.EffortPersistent) {
		t.Errorf("first = %+v; persistent is a mode of the model and no effort level", first)
	}
	if second.ID != "second" || second.SupportsPersistent || !second.TakesEffort("ultra") {
		t.Errorf("second = %+v", second)
	}
}

func TestModelListRefusesACatalogThatListsNothing(t *testing.T) {
	for _, catalog := range []string{`{"models":[]}`, `{}`, `{"models":[{"slug":"a","display_name":"A","visibility":"hide"}]}`, `not json`} {
		if list, err := modelListOfCatalog([]byte(catalog), "1"); err == nil {
			t.Errorf("%s answered %+v; an empty list would empty every picker", catalog, list)
		}
	}
}

func TestModelsModeAsksCodexAndSaysWhyItCannot(t *testing.T) {
	codex := filepath.Join(t.TempDir(), "codex")
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo codex-cli 9.8.7; else cat <<'CATALOG'\n" + catalogForTest + "\nCATALOG\nfi\n"
	if err := os.WriteFile(codex, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODEX_PATH", codex)
	var stdout, stderr strings.Builder
	if code := runModels(&stdout, &stderr); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	var list msg.HarnessModelList
	if err := json.Unmarshal([]byte(stdout.String()), &list); err != nil || list.ProgramVersion != "9.8.7" || len(list.Models) != 2 {
		t.Fatalf("%q read as %+v, %v", stdout.String(), list, err)
	}

	if err := os.WriteFile(codex, []byte("#!/bin/sh\necho the login expired >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if code := runModels(&stdout, &stderr); code != 1 || stdout.String() != "" || !strings.Contains(stderr.String(), "the login expired") {
		t.Fatalf("exit %d, stdout %q, stderr %q; want codex's own words on stderr", code, stdout.String(), stderr.String())
	}
}

// Persistent mode goes out in place of the effort, which comes back with it off.
func TestPersistentModeReplacesTheEffortWhileItIsOn(t *testing.T) {
	bridge := &Bridge{cfg: Config{}}
	if err := bridge.applyStartConfig(StartParams{Effort: "high", Persistent: true}); err != nil {
		t.Fatal(err)
	}
	var sent []string
	send := func() { sent = append(sent, turnEffort(bridge.cfg)) }
	send()
	bridge.HandleConfig(`{"effort":"xhigh"}`)
	send()
	bridge.HandleConfig(`{"persistent":false}`)
	send()
	bridge.HandleConfig(`{"disabled_tools":null}`)
	send()
	bridge.HandleConfig(`{"persistent":true}`)
	send()
	if want := []string{"persistent", "persistent", "xhigh", "xhigh", "persistent"}; !slices.Equal(sent, want) {
		t.Fatalf("turns started with efforts %v, want %v", sent, want)
	}
}

func TestATurnInPersistentModeTellsCodexSo(t *testing.T) {
	_, _, _, started := startTestTurnWith(t, Config{Effort: "high", Persistent: true})
	if started.Effort != "persistent" {
		t.Fatalf("turn/start went out with effort %q, want persistent", started.Effort)
	}
}

func TestTheServiceTierGoesOutWithEachTurn(t *testing.T) {
	bridge := &Bridge{}
	if err := bridge.applyStartConfig(StartParams{ServiceTier: "priority"}); err != nil {
		t.Fatal(err)
	}
	_, _, _, started := startTestTurnWith(t, Config{ServiceTier: bridge.cfg.ServiceTier})
	if started.ServiceTier != "priority" {
		t.Fatalf("turn/start went out with service tier %q, want priority", started.ServiceTier)
	}
	encoded, err := json.Marshal(TurnStartParams{ThreadID: "thread"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "serviceTier") {
		t.Fatalf("turn/start with no tier chosen names one: %s", encoded)
	}
}
