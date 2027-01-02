package sensorlink

import wire "github.com/wendylabsinc/wendy/go/sensorlink"

type Assembler = wire.Assembler
type SensorFrame = wire.SensorFrame

const (
	FlagKeyframe  = wire.FlagKeyframe
	FlagLastChunk = wire.FlagLastChunk
)
