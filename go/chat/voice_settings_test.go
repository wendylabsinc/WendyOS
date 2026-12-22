package chat

import "testing"

func TestVoiceKeyIsIndependentOfLocalCredentials(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("WENDY_VOICE_API_KEY", "")
	t.Setenv("WENDY_CHAT_API_KEY", "custom-server-key")
	local := Config{Provider: "local", BaseURL: "http://localhost:1234/v1", APIKey: "local-only-key"}
	if got := resolveVoiceKey(local, Config{}); got != "" {
		t.Fatal("local credential must not be used for OpenAI voice")
	}
	cloud := Config{Provider: "openai", BaseURL: DefaultBaseURL("openai"), APIKey: "backend-key"}
	if got := resolveVoiceKey(cloud, Config{}); got != "backend-key" {
		t.Fatal("official OpenAI backend credential should be reusable")
	}
	saved := Config{Provider: "openai", BaseURL: DefaultBaseURL("openai"), APIKey: "saved-voice-key"}
	if got := resolveVoiceKey(cloud, saved); got != "saved-voice-key" {
		t.Fatal("a separately chosen voice key should override the backend key")
	}
	t.Setenv("OPENAI_API_KEY", "openai-env-key")
	if got := resolveVoiceKey(local, saved); got != "openai-env-key" {
		t.Fatal("OpenAI environment should override saved voice credentials")
	}
	t.Setenv("WENDY_VOICE_API_KEY", "voice-env-key")
	if got := resolveVoiceKey(local, saved); got != "voice-env-key" {
		t.Fatal("voice-specific environment should take precedence")
	}
}
