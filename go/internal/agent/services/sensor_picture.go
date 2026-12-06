package services

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"

	"github.com/wendylabsinc/wendy/go/internal/agent/data/thermal"
	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
	agentpb "github.com/wendylabsinc/wendy/go/proto/gen/agentpb"
)

// A sensor's readings are recorded as they are. A picture of them is made
// only where a campaign source asks for one (capture.store: picture or both),
// and this is where it is made: one grid reading in, one picture out.

// sensorPictureWidth is the width a picture is scaled up towards so that it
// can be looked at: each value becomes a square of the largest whole number
// of pixels that keeps the picture within it. Pictures are scaled up here and
// nowhere else.
const sensorPictureWidth = 640

// sensorPictureJPEGQuality is the quality the pictures are compressed at
// before the camera path takes them.
const sensorPictureJPEGQuality = 90

// celsiusToKelvin is zero degrees Celsius in kelvin.
const celsiusToKelvin = 273.15

// signedValueBias moves a signed 16-bit value into the unsigned counts the
// thermal package measures in, keeping the order of the values.
const signedValueBias = 1 << 15

// sensorPictureScale is how many pixels wide and high one value is drawn.
func sensorPictureScale(grid *ros2sensor.Grid) int {
	return max(1, sensorPictureWidth/grid.Width)
}

// renderSensorGrid draws one reading of a grid: its values become
// temperatures by the scale the grid states, the thermal palette colours them
// over the range the reading holds, and each is drawn sensorPictureScale
// pixels square (nearest neighbour, so a value stays one flat square).
func renderSensorGrid(grid *ros2sensor.Grid, values []byte) (*image.RGBA, error) {
	if grid == nil || grid.Width <= 0 || grid.Height <= 0 || grid.PerDegreeCelsius <= 0 {
		return nil, fmt.Errorf("reading has no grid to draw: %+v", grid)
	}
	if len(values) != grid.Bytes() {
		return nil, fmt.Errorf("reading of %d bytes is not one %dx%d grid of %d bytes", len(values), grid.Width, grid.Height, grid.Bytes())
	}
	counts := make([]byte, len(values))
	for i := 0; i < len(values); i += 2 {
		value := int16(binary.LittleEndian.Uint16(values[i:]))
		binary.LittleEndian.PutUint16(counts[i:], uint16(int32(value)+signedValueBias))
	}
	width, height, stride := uint32(grid.Width), uint32(grid.Height), uint32(grid.Width)*2
	var noReading []uint32
	if grid.HasNoReading {
		noReading = []uint32{uint32(int32(grid.NoReading) + signedValueBias)}
	}
	frame, err := thermal.Decode(counts, &agentpb.RawFormat{Width: width, Height: height, BytesPerLine: stride,
		ThermalPlane: &agentpb.ThermalPlane{Version: 1, Width: width, Height: height, RowStrideBytes: stride, InvalidValues: noReading,
			Temperature: &agentpb.ThermalLinearTemperature{
				KelvinPerCount: 1 / grid.PerDegreeCelsius,
				KelvinOffset:   celsiusToKelvin - signedValueBias/grid.PerDegreeCelsius,
				Provenance:     fmt.Sprintf("sensor grid values, %g per degree Celsius", grid.PerDegreeCelsius),
			}}})
	if err != nil {
		return nil, err
	}
	small := frame.Image()
	scale := sensorPictureScale(grid)
	if scale == 1 {
		return small, nil
	}
	picture := image.NewRGBA(image.Rect(0, 0, grid.Width*scale, grid.Height*scale))
	for y := 0; y < grid.Height; y++ {
		row := picture.Pix[y*scale*picture.Stride : y*scale*picture.Stride+picture.Stride]
		for x := 0; x < grid.Width; x++ {
			pixel := small.Pix[y*small.Stride+x*4 : y*small.Stride+x*4+4]
			for i := 0; i < scale; i++ {
				copy(row[(x*scale+i)*4:], pixel)
			}
		}
		for i := 1; i < scale; i++ {
			copy(picture.Pix[(y*scale+i)*picture.Stride:], row)
		}
	}
	return picture, nil
}

// sensorPictureFrame draws one tapped grid reading as the frame a produced
// source publishes: the picture carries the reading's placed time, and number
// is the reading's place among its topic's readings.
func sensorPictureFrame(m ros2sensor.Message, number uint32) (producedFrame, error) {
	picture, err := renderSensorGrid(m.Grid, m.Values)
	if err != nil {
		return producedFrame{}, err
	}
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, picture, &jpeg.Options{Quality: sensorPictureJPEGQuality}); err != nil {
		return producedFrame{}, err
	}
	size := picture.Bounds().Size()
	return producedFrame{jpeg: encoded.Bytes(), width: size.X, height: size.Y, taken: m.Taken, number: number}, nil
}
