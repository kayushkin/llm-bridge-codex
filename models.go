package main

// -models mode: the models codex offers on this machine's login, with the
// efforts each one takes, as one msg.HarnessModelList on stdout. On failure
// it says why on stderr and exits 1.
//
// `codex debug models` prints the catalog the picker in codex itself is drawn
// from. It asks OpenAI for a fresh one first and makes no model call
// (measured against codex-cli 0.180.0 on 2026-12-28).

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/kayushkin/llm-bridge/msg"
)

// modelListTimeout bounds asking codex for its catalog and its version.
const modelListTimeout = 45 * time.Second

// codexCatalogModelListed is the visibility of a model codex offers a person.
// It keeps others for its own use (codex-auto-review).
const codexCatalogModelListed = "list"

// codexCatalog is what `codex debug models` prints, as far as it is read here.
type codexCatalog struct {
	Models []codexCatalogModel `json:"models"`
}

type codexCatalogModel struct {
	Slug                     string `json:"slug"`
	DisplayName              string `json:"display_name"`
	Description              string `json:"description"`
	Visibility               string `json:"visibility"`
	Priority                 int    `json:"priority"`
	ContextWindow            int    `json:"context_window"`
	DefaultReasoningLevel    string `json:"default_reasoning_level"`
	SupportedReasoningLevels []struct {
		Effort      string `json:"effort"`
		Description string `json:"description"`
	} `json:"supported_reasoning_levels"`
	// ServiceTiers are the speeds beside the standard one that the login's
	// plan offers.
	ServiceTiers []struct {
		ID          string `json:"id"`
		Name        string `json:"name"`
		Description string `json:"description"`
	} `json:"service_tiers"`
}

func runModels(stdout, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), modelListTimeout)
	defer cancel()
	list, err := readModelList(ctx, loadConfig().CodexPath)
	if err == nil {
		err = json.NewEncoder(stdout).Encode(list)
	}
	if err != nil {
		fmt.Fprintf(stderr, "-models: %v\n", err)
		return 1
	}
	return 0
}

func readModelList(ctx context.Context, codexPath string) (msg.HarnessModelList, error) {
	version, err := codexOutput(ctx, codexPath, "--version")
	if err != nil {
		return msg.HarnessModelList{}, err
	}
	catalog, err := codexOutput(ctx, codexPath, "debug", "models")
	if err != nil {
		return msg.HarnessModelList{}, err
	}
	// "codex-cli 0.180.0"
	words := strings.Fields(string(version))
	if len(words) == 0 {
		return msg.HarnessModelList{}, fmt.Errorf("%s --version answered nothing", codexPath)
	}
	return modelListOfCatalog(catalog, words[len(words)-1])
}

func codexOutput(ctx context.Context, codexPath string, arguments ...string) ([]byte, error) {
	output, err := exec.CommandContext(ctx, codexPath, arguments...).Output()
	if err == nil {
		return output, nil
	}
	command := codexPath + " " + strings.Join(arguments, " ")
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s did not answer in time: %w", command, ctx.Err())
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) > 0 {
		return nil, fmt.Errorf("%s: %w: %s", command, err, truncateForError(strings.TrimSpace(string(exit.Stderr))))
	}
	return nil, fmt.Errorf("%s: %w", command, err)
}

// modelListOfCatalog is the catalog's listed models, in the order codex shows
// them.
func modelListOfCatalog(raw []byte, programVersion string) (msg.HarnessModelList, error) {
	var catalog codexCatalog
	if err := json.Unmarshal(raw, &catalog); err != nil {
		return msg.HarnessModelList{}, fmt.Errorf("read codex's model catalog: %w", err)
	}
	listed := slices.DeleteFunc(catalog.Models, func(model codexCatalogModel) bool { return model.Visibility != codexCatalogModelListed })
	if len(listed) == 0 {
		return msg.HarnessModelList{}, errors.New("codex's model catalog lists no model")
	}
	slices.SortStableFunc(listed, func(a, b codexCatalogModel) int { return cmp.Compare(a.Priority, b.Priority) })
	list := msg.HarnessModelList{Harness: harness, ProgramVersion: programVersion, Models: make([]msg.HarnessModel, 0, len(listed))}
	for _, model := range listed {
		if model.Slug == "" || model.DisplayName == "" {
			return msg.HarnessModelList{}, fmt.Errorf("codex's model catalog lists a model without a slug or a name: %+v", model)
		}
		offered := msg.HarnessModel{ID: msg.ModelID(model.Slug), Name: model.DisplayName, Description: model.Description,
			Efforts: []msg.HarnessModelEffort{}, DefaultEffort: model.DefaultReasoningLevel, ContextWindow: model.ContextWindow,
			ServiceTiers: []msg.HarnessModelServiceTier{}}
		for _, level := range model.SupportedReasoningLevels {
			if level.Effort == msg.EffortPersistent {
				offered.SupportsPersistent = true
				continue
			}
			offered.Efforts = append(offered.Efforts, msg.HarnessModelEffort{Value: level.Effort, Description: level.Description})
		}
		for _, tier := range model.ServiceTiers {
			if tier.ID == "" || tier.Name == "" {
				return msg.HarnessModelList{}, fmt.Errorf("codex's model catalog gives %s a service tier without an id or a name: %+v", model.Slug, tier)
			}
			// OutsidePlan stays false: a ChatGPT plan covers every tier the
			// catalog offers it, and uses its allowance up faster at one
			// (learn.chatgpt.com/docs/agent-configuration/speed, 2026-12-28).
			offered.ServiceTiers = append(offered.ServiceTiers, msg.HarnessModelServiceTier{ID: tier.ID, Name: tier.Name, Description: tier.Description})
		}
		list.Models = append(list.Models, offered)
	}
	return list, nil
}
