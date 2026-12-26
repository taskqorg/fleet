package obs

import (
	"bytes"
	"context"
	"log"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"time"
)

const GoProfilePrefix = "go.profile."

type functionTime struct{ self, cumulative int64 }

// RunGoProfiles samples the current service until shutdown. Only one caller owns
// these process-wide runtime profiles.
func RunGoProfiles(ctx context.Context) {
	if os.Getenv("FLEET_GO_PROFILING") == "off" {
		return
	}
	runGoProfiles(ctx, time.Minute, 10*time.Second)
}

func runGoProfiles(ctx context.Context, interval, cpuWindow time.Duration) {
	runtime.SetBlockProfileRate(int(time.Millisecond))
	defer runtime.SetBlockProfileRate(0)
	oldMutexRate := runtime.SetMutexProfileFraction(10)
	defer runtime.SetMutexProfileFraction(oldMutexRate)

	tick := time.NewTicker(interval)
	defer tick.Stop()
	previous := map[string]map[string]functionTime{"block": {}, "mutex": {}}
	for start := time.Now(); ctx.Err() == nil; start = time.Now() {
		var cpu bytes.Buffer
		if err := pprof.StartCPUProfile(&cpu); err != nil {
			log.Printf("Go CPU profile: %v", err)
		} else {
			timer := time.NewTimer(cpuWindow)
			select {
			case <-ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			pprof.StopCPUProfile()
			if ctx.Err() != nil {
				return
			}
			recordGoProfile(ctx, start, "cpu", cpu.Bytes(), nil)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		for _, kind := range []string{"block", "mutex"} {
			var profile bytes.Buffer
			if err := pprof.Lookup(kind).WriteTo(&profile, 0); err != nil {
				log.Printf("Go %s profile: %v", kind, err)
				previous[kind] = nil
				continue
			}
			// A failed snapshot leaves a gap. The next readable snapshot establishes a fresh baseline.
			previous[kind] = recordGoProfile(ctx, start, kind, profile.Bytes(), previous[kind])
		}
	}
}

func recordGoProfile(ctx context.Context, start time.Time, kind string, data []byte, previous map[string]functionTime) map[string]functionTime {
	values, err := goProfileTimes(data)
	if err != nil {
		log.Printf("Go %s profile: %v", kind, err)
		return nil
	}
	if kind != "cpu" && previous == nil {
		return values
	}
	name := GoProfilePrefix + kind
	_, marker := StartAt(ctx, name, KindCheck, start)
	marker.EndReading()
	var totalSelf int64
	for fn, value := range values {
		totalSelf += max(0, value.self-previous[fn].self)
	}
	// Rank on read. A fixed number of cumulative rows can fill with wrappers
	// and hide meaningful work further down the same call stacks.
	cutoff := max(1, totalSelf/100)
	for fn, value := range values {
		old := previous[fn]
		cumulative := value.cumulative - old.cumulative
		if cumulative < cutoff {
			continue
		}
		_, span := StartAt(ctx, name+"/"+fn, KindCheck, start)
		span.DurationNs = uint64(cumulative)
		self := max(0, value.self-old.self)
		span.Set("fleet.profile.self_ms", strconv.FormatFloat(float64(self)/1e6, 'f', -1, 64))
		span.EndReading()
	}
	return values
}
