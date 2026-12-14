package minilog

import (
	"bytes"
	"testing"
)

func TestGoldenFatal(t *testing.T) {
	var got []string
	for _, color := range []bool{false, true} {
		buf := new(bytes.Buffer)
		AddLogger("goldenfatal", buf, DEBUG, color)
		fatalNoExit(func() {
			Fatal("fatal %d", 1)
			Fatalln("fatalln", 2, "x")
		})
		got = append(got, stripTime(t, buf.String())...)
		DelLogger("goldenfatal")
	}
	checkGolden(t, "golden_fatal.txt", got)
}
