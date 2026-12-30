package savedaccount

import (
	"errors"
	"fmt"

	"github.com/wendylabsinc/wendy/go/internal/shared/config"
)

// ErrSignedOut indicates there are no saved accounts to rename.
var ErrSignedOut = errors.New("not logged in")

// Rename changes an exact context name. A nil source selects the current
// context at the time of the edit. The previous name is returned on success.
func Rename(source *string, name string) (string, error) {
	var previous string
	err := updateContext(func(cfg *config.Config) (bool, error) {
		if len(cfg.Auth) == 0 {
			return false, ErrSignedOut
		}
		if source != nil {
			previous = *source
		} else {
			previous = cfg.CurrentContext
			if previous == "" {
				return false, fmt.Errorf("no current context to rename; pass both the old and new name")
			}
		}
		if name == "" {
			return false, fmt.Errorf("new context name must not be empty")
		}
		if name == previous {
			return false, fmt.Errorf("context is already named %q", name)
		}
		target, ok := cfg.ContextByName(previous)
		if !ok {
			return false, fmt.Errorf("no auth context named %q", previous)
		}
		if _, taken := cfg.ContextByName(name); taken {
			return false, fmt.Errorf("a context named %q already exists", name)
		}
		target.Name = name
		if cfg.CurrentContext == previous {
			cfg.CurrentContext = name
		}
		return true, nil
	})
	return previous, err
}

// ClearDefault removes the explicit selection and leaves all sessions intact.
func ClearDefault() error {
	return updateContext(func(cfg *config.Config) (bool, error) {
		cfg.CurrentContext = ""
		return true, nil
	})
}

// Default returns the current context assigned by config.Load, including any
// legacy or single-account selection. If the selected name no longer exists,
// Default clears it and returns the missing name instead.
func Default() (current *config.AuthConfig, cleared string, err error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, "", fmt.Errorf("loading config: %w", err)
	}
	current, ok := cfg.ContextByName(cfg.CurrentContext)
	if ok || cfg.CurrentContext == "" {
		return current, "", nil
	}
	// Recheck under the lock. A login or selection made since Load wins.
	err = updateContext(func(latest *config.Config) (bool, error) {
		current, _ = latest.ContextByName(latest.CurrentContext)
		if current != nil || latest.CurrentContext == "" {
			return false, nil
		}
		cleared = latest.CurrentContext
		latest.CurrentContext = ""
		return true, nil
	})
	return current, cleared, err
}

// Preserve the distinction between storage failures and validation errors.
func updateContext(edit func(*config.Config) (bool, error)) error {
	stage := "loading"
	err := config.Update(func(cfg *config.Config) (bool, error) {
		changed, err := edit(cfg)
		if err != nil {
			stage = ""
			return false, err
		}
		stage = "saving"
		return changed, nil
	})
	if err != nil && stage != "" {
		return fmt.Errorf("%s config: %w", stage, err)
	}
	return err
}
