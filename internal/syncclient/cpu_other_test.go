//go:build !unix

package syncclient_test

import "time"

// The overhead benchmark needs getrusage, so it skips itself here.
const cpuMeasurable = false

func processCPU() time.Duration { return 0 }
