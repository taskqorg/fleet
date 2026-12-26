package obs

import (
	"bytes"
	"cmp"
	"context"
	"log"
	"os"
	"runtime"
	"runtime/pprof"
	"slices"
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
	type frame struct {
		name string
		functionTime
	}
	var frames []frame
	for fn, value := range values {
		old := previous[fn]
		self, cumulative := value.self-old.self, value.cumulative-old.cumulative
		if cumulative > 0 {
			frames = append(frames, frame{fn, functionTime{max(0, self), cumulative}})
		}
	}
	seen := make(map[string]bool)
	for _, weight := range []func(frame) int64{
		func(f frame) int64 { return f.self },
		func(f frame) int64 { return f.cumulative },
	} {
		slices.SortFunc(frames, func(a, b frame) int {
			if byWeight := cmp.Compare(weight(b), weight(a)); byWeight != 0 {
				return byWeight
			}
			return cmp.Compare(a.name, b.name)
		})
		for _, f := range frames[:min(10, len(frames))] {
			if weight(f) == 0 || seen[f.name] {
				continue
			}
			seen[f.name] = true
			_, span := StartAt(ctx, name+"/"+f.name, KindCheck, start)
			span.DurationNs = uint64(f.cumulative)
			span.Set("fleet.profile.self_ms", strconv.FormatFloat(float64(f.self)/1e6, 'f', -1, 64))
			span.EndReading()
		}
	}
	return values
}
