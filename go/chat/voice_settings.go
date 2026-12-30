package chat

import (
	"os"
	"path/filepath"
)

// VoiceKey resolves credentials independently of the reasoning model. A local
// or custom backend credential must never be forwarded to OpenAI for voice.
func VoiceKey(backend Config) string {
	path, err := voiceSettingsPath()
	if err != nil {
		return resolveVoiceKey(backend, Config{})
	}
	saved, _ := loadSettings(path)
	return resolveVoiceKey(backend, saved)
}

func resolveVoiceKey(backend, saved Config) string {
	key := firstValue(os.Getenv("WENDY_VOICE_API_KEY"), os.Getenv("OPENAI_API_KEY"))
	if RequiredAPIKeyEnv(saved) == "OPENAI_API_KEY" {
		key = firstValue(key, saved.APIKey)
	}
	if RequiredAPIKeyEnv(backend) == "OPENAI_API_KEY" {
		key = firstValue(key, backend.APIKey)
	}
	return key
}

func voiceSettingsPath() (string, error) {
	path, err := settingsPath()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(path), "voice.json"), nil
}

func SaveVoiceKey(key string) error {
	path, err := voiceSettingsPath()
	if err != nil {
		return err
	}
	return saveSettings(path, Config{Provider: "openai", BaseURL: DefaultBaseURL("openai"), Model: "gpt-live-1", APIKey: key})
}
