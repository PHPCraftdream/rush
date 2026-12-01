package prompt

import (
	"context"
	_ "embed"

	"github.com/PHPCraftdream/rush/internal/config"
)

//go:embed coder.md.tpl
var coderPromptTemplate []byte

//go:embed task.md.tpl
var taskPromptTemplate []byte

//go:embed initialize.md.tpl
var initializePromptTemplate []byte

// CoderPrompt constructs the coder prompt from its embedded template.
func CoderPrompt(opts ...Option) (*Prompt, error) {
	return NewPrompt("coder", string(coderPromptTemplate), opts...)
}

// TaskPrompt constructs the task prompt from its embedded template.
func TaskPrompt(opts ...Option) (*Prompt, error) {
	return NewPrompt("task", string(taskPromptTemplate), opts...)
}

// InitializePrompt builds the one-shot initialization prompt. Nothing was
// resolved against an earlier generation, so the current config IS the pinned
// config. Passed explicitly all the same -- Build no longer fetches it.
func InitializePrompt(cfg *config.ConfigStore) (string, error) {
	p, err := NewPrompt("initialize", string(initializePromptTemplate))
	if err != nil {
		return "", err
	}
	// One-shot, not part of a turn: nothing was resolved against an earlier
	// generation, so the current config IS the pinned config. Passed
	// explicitly all the same -- Build no longer fetches it.
	return p.Build(context.Background(), "", "", cfg, cfg.Config(), false)
}
