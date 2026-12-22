package backend

import "github.com/wendylabsinc/wendy/go/telemetry"

type LogLevel = telemetry.LogLevel
type LogRecord = telemetry.LogRecord

const (
	LogUnknown = telemetry.LogUnknown
	LogTrace   = telemetry.LogTrace
	LogDebug   = telemetry.LogDebug
	LogInfo    = telemetry.LogInfo
	LogWarn    = telemetry.LogWarn
	LogError   = telemetry.LogError
	LogFatal   = telemetry.LogFatal
)
