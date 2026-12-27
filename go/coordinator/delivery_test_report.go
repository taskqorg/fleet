package main

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"time"
)

const ciTestReportFile = "go-tests-v1.json.gz"

type ciTestArtifact struct {
	State, Name, Head, Event, SHA256 string
	Run, Attempt, Job, Artifact      int64
	Bytes                            int
	Zip                              []byte
}

type ciTestSample struct {
	ID, Repeat int
	Parent     *int
	Name       string
	Group      string
	Outcome    string
	Start, End *time.Time
	Elapsed    *float64
	Pauses     []struct {
		Pause, Cont *time.Time
	}
}

type ciTestStream struct {
	Pkg, Shard, Outcome string
	Start, End          *time.Time
	Elapsed             *float64
	Cached              bool
	Tests, Subtests     []ciTestSample
}

type ciTestReport struct {
	Version                          int
	State, Runner, BuildCache        string
	CompileStart, TestStart, TestEnd *time.Time
	Compile, Execution               *float64
	Streams                          []ciTestStream
}

var ciTestName = regexp.MustCompile(`^[\pL\pN_]{1,256}$`)
var ciTestPackage = regexp.MustCompile(`^fleet(?:/[A-Za-z0-9_.-]+){0,32}$`)
var ciTestGroup = regexp.MustCompile(`^(?:serial|parallel|parallel-parent)-[1-9][0-9]*$`)
var ciTestShard = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func ciTestOutcome(value string) bool {
	return value == "pass" || value == "fail" || value == "skip" || value == ""
}

func ciTestInterval(start, end *time.Time, elapsed *float64) bool {
	return (start == nil || end == nil || !end.Before(*start)) && (elapsed == nil || *elapsed >= 0)
}

func decodeCITestReport(artifact ciTestArtifact) (ciTestReport, []byte, error) {
	var report ciTestReport
	if artifact.Bytes != len(artifact.Zip) || artifact.SHA256 != fmt.Sprintf("%x", sha256.Sum256(artifact.Zip)) {
		return report, nil, fmt.Errorf("CI test archive digest or size differs")
	}
	archive, err := zip.NewReader(bytes.NewReader(artifact.Zip), int64(len(artifact.Zip)))
	if err != nil || len(archive.File) != 1 || archive.File[0].Name != ciTestReportFile ||
		archive.File[0].UncompressedSize64 > 8<<20 || !archive.File[0].Mode().IsRegular() {
		return report, nil, fmt.Errorf("expected one compressed CI test report")
	}
	entry, err := archive.File[0].Open()
	if err != nil {
		return report, nil, err
	}
	defer entry.Close()
	compressed, err := io.ReadAll(io.LimitReader(entry, 8<<20+1))
	if err != nil || len(compressed) > 8<<20 {
		return report, nil, fmt.Errorf("could not read compressed CI test report")
	}
	report, err = readCITestReport(compressed)
	return report, compressed, err
}

func readCITestReport(compressed []byte) (ciTestReport, error) {
	var report ciTestReport
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return report, err
	}
	defer reader.Close()
	raw, err := io.ReadAll(io.LimitReader(reader, 32<<20+1))
	if err != nil || len(raw) > 32<<20 {
		return report, fmt.Errorf("could not decompress CI test report")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&report) != nil || decoder.Decode(new(any)) != io.EOF || !report.valid() {
		return ciTestReport{}, fmt.Errorf("invalid CI test report version, state or samples")
	}
	return report, nil
}

func (r ciTestReport) valid() bool {
	if r.Version != 1 || !slices.Contains([]string{"complete", "partial"}, r.State) ||
		!slices.Contains([]string{"github-hosted", "self-hosted"}, r.Runner) ||
		!slices.Contains([]string{"restored", "restore-failed", "miss"}, r.BuildCache) ||
		!ciTestInterval(r.CompileStart, r.TestStart, r.Compile) || !ciTestInterval(r.TestStart, r.TestEnd, r.Execution) {
		return false
	}
	if r.State == "complete" && (r.Compile == nil || r.Execution == nil || len(r.Streams) == 0) {
		return false
	}
	seenShards := map[string]bool{}
	for _, stream := range r.Streams {
		if !ciTestPackage.MatchString(stream.Pkg) || !ciTestShard.MatchString(stream.Shard) || seenShards[stream.Shard] ||
			!ciTestOutcome(stream.Outcome) || !ciTestInterval(stream.Start, stream.End, stream.Elapsed) {
			return false
		}
		seenShards[stream.Shard] = true
		groups := map[int]string{}
		names := map[string]int{}
		for _, sample := range stream.Tests {
			if !ciTestName.MatchString(sample.Name) || sample.Parent != nil || names[sample.Name]+1 != sample.Repeat ||
				groups[sample.ID] != "" || !sample.valid() {
				return false
			}
			names[sample.Name] = sample.Repeat
			groups[sample.ID] = sample.Group
		}
		for _, sample := range stream.Subtests {
			if sample.Name != "" || groups[sample.ID] != "" || !sample.valid() ||
				sample.Parent == nil && r.State == "complete" ||
				sample.Parent != nil && (*sample.Parent >= sample.ID || groups[*sample.Parent] == "" ||
					groups[*sample.Parent] != sample.Group && sample.Group != fmt.Sprintf("parallel-parent-%d", *sample.Parent)) {
				return false
			}
			groups[sample.ID] = sample.Group
		}
	}
	return true
}

func (s ciTestSample) valid() bool {
	if s.ID <= 0 || s.Repeat <= 0 || !ciTestGroup.MatchString(s.Group) ||
		!ciTestOutcome(s.Outcome) || !ciTestInterval(s.Start, s.End, s.Elapsed) {
		return false
	}
	for _, pause := range s.Pauses {
		if !ciTestInterval(pause.Pause, pause.Cont, nil) {
			return false
		}
	}
	return true
}
