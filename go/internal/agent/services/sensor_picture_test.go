package services

import (
	"bytes"
	"encoding/binary"
	"image/color"
	"image/jpeg"
	"math"
	"testing"
	"time"

	"github.com/wendylabsinc/wendy/go/internal/agent/ros2sensor"
)

// thermalPaletteHotEnd and thermalPaletteColdEnd are the two ends of the
// thermal package's palette (thermal.Frame.Image).
var (
	thermalPaletteHotEnd  = color.RGBA{252, 255, 164, 255}
	thermalPaletteColdEnd = color.RGBA{0, 0, 0, 255}
)

// testGrid is a small grid, so the test states its own geometry and scale
// rather than a sensor's.
var testGrid = &ros2sensor.Grid{Width: 4, Height: 3, PerDegreeCelsius: 50}

// gridValues is a reading of testGrid at 20 degrees Celsius everywhere, but
// for one hotter and one colder cell, the colder one below freezing.
func gridValues(grid *ros2sensor.Grid, hotX, hotY, coldX, coldY int) []byte {
	values := make([]byte, grid.Bytes())
	set := func(x, y int, celsius float64) {
		binary.LittleEndian.PutUint16(values[(y*grid.Width+x)*2:], uint16(int16(celsius*grid.PerDegreeCelsius)))
	}
	for y := 0; y < grid.Height; y++ {
		for x := 0; x < grid.Width; x++ {
			set(x, y, 20)
		}
	}
	set(hotX, hotY, 36.5)
	set(coldX, coldY, -4)
	return values
}

func TestRenderSensorGridScalesUpByAWholeFactorAndColoursByTemperature(t *testing.T) {
	picture, err := renderSensorGrid(testGrid, gridValues(testGrid, 2, 1, 0, 2))
	if err != nil {
		t.Fatal(err)
	}
	scale := sensorPictureWidth / testGrid.Width
	if size := picture.Bounds().Size(); size.X != testGrid.Width*scale || size.Y != testGrid.Height*scale || size.X != sensorPictureWidth {
		t.Fatalf("picture is %dx%d, want each of the %dx%d values %d pixels square", size.X, size.Y, testGrid.Width, testGrid.Height, scale)
	}
	// Every pixel of a value's square is that value's colour: nearest
	// neighbour, nothing blended at the edges.
	for _, corner := range [][2]int{{0, 0}, {scale - 1, 0}, {0, scale - 1}, {scale - 1, scale - 1}} {
		if got := picture.RGBAAt(2*scale+corner[0], 1*scale+corner[1]); got != thermalPaletteHotEnd {
			t.Fatalf("hottest cell at +%v is %v, want the palette's hot end %v", corner, got, thermalPaletteHotEnd)
		}
		if got := picture.RGBAAt(0*scale+corner[0], 2*scale+corner[1]); got != thermalPaletteColdEnd {
			t.Fatalf("coldest cell (below freezing) at +%v is %v, want the palette's cold end %v", corner, got, thermalPaletteColdEnd)
		}
	}
	if mid := picture.RGBAAt(0, 0); mid == thermalPaletteHotEnd || mid == thermalPaletteColdEnd {
		t.Fatalf("a cell between the extremes is drawn as an extreme: %v", mid)
	}
}

// A pixel with no reading is no temperature: it is drawn grey and does not
// stretch the range the palette is spread over.
func TestRenderSensorGridLeavesAPixelWithNoReadingOutOfTheRange(t *testing.T) {
	grid := &ros2sensor.Grid{Width: 4, Height: 3, PerDegreeCelsius: 50, NoReading: math.MinInt16, HasNoReading: true}
	values := gridValues(grid, 2, 1, 0, 2)
	binary.LittleEndian.PutUint16(values[(0*grid.Width+3)*2:], uint16(grid.NoReading)&0xffff)
	picture, err := renderSensorGrid(grid, values)
	if err != nil {
		t.Fatal(err)
	}
	scale := sensorPictureScale(grid)
	if got := picture.RGBAAt(3*scale, 0); got != (color.RGBA{80, 80, 80, 255}) {
		t.Fatalf("the pixel with no reading is %v, want grey", got)
	}
	if got := picture.RGBAAt(0, 2*scale); got != thermalPaletteColdEnd {
		t.Fatalf("the coldest reading is %v, want the palette's cold end: the pixel with no reading took it", got)
	}
}

func TestRenderSensorGridRefusesAReadingThatIsNotItsGrid(t *testing.T) {
	if _, err := renderSensorGrid(testGrid, make([]byte, testGrid.Bytes()-2)); err == nil {
		t.Fatal("a short reading was drawn")
	}
	if _, err := renderSensorGrid(nil, nil); err == nil {
		t.Fatal("a reading with no grid was drawn")
	}
}

func TestSensorPictureFrameCarriesTheReadingsTimeAndNumber(t *testing.T) {
	taken := time.Unix(1_700_000_000, 123_456_789)
	frame, err := sensorPictureFrame(ros2sensor.Message{Grid: testGrid, Values: gridValues(testGrid, 1, 1, 3, 0), Taken: taken}, 41)
	if err != nil {
		t.Fatal(err)
	}
	if !frame.taken.Equal(taken) || frame.number != 41 {
		t.Fatalf("frame taken %v number %d, want the reading's %v and 41", frame.taken, frame.number, taken)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(frame.jpeg))
	if err != nil {
		t.Fatalf("the frame is not a JPEG picture: %v", err)
	}
	if cfg.Width != frame.width || cfg.Height != frame.height || cfg.Width != sensorPictureWidth {
		t.Fatalf("JPEG is %dx%d, frame says %dx%d", cfg.Width, cfg.Height, frame.width, frame.height)
	}
}
