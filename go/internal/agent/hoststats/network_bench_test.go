package hoststats

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func BenchmarkParseProcNetDev(b *testing.B) {
	for _, n := range []int{4, 64} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			var input strings.Builder
			var want []NetworkInterface
			for i := 0; i < n; i++ {
				name := fmt.Sprintf("eth%d", i)
				rx, tx := uint64(i+1)<<33, uint64(i+2)<<34
				fmt.Fprintf(&input, " %s: %d 2 3 4 5 6 7 8 %d 10 11 12 13 14 15 16\n", name, rx, tx)
				want = append(want, NetworkInterface{Name: name, ReceivedBytes: rx, SentBytes: tx})
			}
			data := []byte(input.String())
			got, err := ParseProcNetDev(data)
			if err != nil || !reflect.DeepEqual(got, want) {
				b.Fatalf("fixture differs: got %v, error %v, want %v", got, err, want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for range b.N {
				if _, err := ParseProcNetDev(data); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
