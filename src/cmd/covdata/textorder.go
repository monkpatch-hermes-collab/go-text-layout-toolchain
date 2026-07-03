// Copyright 2026 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package main

import (
	"flag"
	"fmt"
	"internal/coverage"
	"internal/coverage/calloc"
	"internal/coverage/cmerge"
	"internal/coverage/decodecounter"
	"internal/coverage/decodemeta"
	"internal/coverage/pods"
	"os"
	"sort"
	"strings"
)

var textorderoutflag *string
var textorderscoreflag *string
var textorderminflag *uint64
var textorderliteralsflag *bool
var textorderstatsflag *bool

func makeTextOrderOp() covOperation {
	textorderoutflag = flag.String("o", "", "Output text symbol order to file (default stdout)")
	textorderscoreflag = flag.String("score", "max", "Function score: max, first, or sum")
	textorderminflag = flag.Uint64("min", 1, "Minimum function score to emit")
	textorderliteralsflag = flag.Bool("literals", false, "Include function literals in the generated order")
	textorderstatsflag = flag.Bool("stats", false, "Print textorder statistics to stderr")
	t := &textOrderState{
		cm: &cmerge.Merger{},
	}
	return t
}

type textOrderState struct {
	calloc.BatchCounterAlloc

	cm  *cmerge.Merger
	mm  map[pkfunc]decodecounter.FuncPayload
	pkm map[uint32]uint32

	pkgName       string
	pkgImportPath string

	funcs []textOrderFunc

	packages        int
	functions       int
	functionsSeen   int
	literalsSkipped int
}

type textOrderFunc struct {
	symbol string
	score  uint64
	seq    int
}

func (t *textOrderState) Usage(msg string) {
	if len(msg) > 0 {
		fmt.Fprintf(os.Stderr, "error: %s\n", msg)
	}
	fmt.Fprintf(os.Stderr, "usage: go tool covdata %s -i=<directories> [-o=<file>]\n\n", textOrderMode)
	flag.PrintDefaults()
	fmt.Fprintf(os.Stderr, "\nExamples:\n\n")
	fmt.Fprintf(os.Stderr, "  go tool covdata textorder -i=profdir -o=hot.order\n\n")
	fmt.Fprintf(os.Stderr, "  \treads coverage data files from profdir and writes\n")
	fmt.Fprintf(os.Stderr, "  \ta linker -textorder symbol list, hottest functions first.\n")
	Exit(2)
}

func (t *textOrderState) Setup() {
	if *indirsflag == "" {
		t.Usage("select input directories with '-i' option")
	}
	switch *textorderscoreflag {
	case "max", "first", "sum":
	default:
		t.Usage(fmt.Sprintf("unknown score mode %q", *textorderscoreflag))
	}
}

func (t *textOrderState) BeginPod(p pods.Pod) {
	t.mm = make(map[pkfunc]decodecounter.FuncPayload)
}

func (t *textOrderState) EndPod(p pods.Pod) {
}

func (t *textOrderState) VisitMetaDataFile(mdf string, mfr *decodemeta.CoverageMetaFileReader) {
	if err := t.cm.SetModeAndGranularity(mdf, mfr.CounterMode(), mfr.CounterGranularity()); err != nil {
		fatal("%v", err)
	}

	// Record legal package/function indexes for consistency checks when
	// reading counter data files, following the pattern used by dump.go.
	t.pkm = make(map[uint32]uint32)
	np := uint32(mfr.NumPackages())
	payload := []byte{}
	for pkIdx := uint32(0); pkIdx < np; pkIdx++ {
		pd, p, err := mfr.GetPackageDecoder(pkIdx, payload)
		payload = p
		if err != nil {
			fatal("reading pkg %d from meta-file %s: %s", pkIdx, mdf, err)
		}
		t.pkm[pkIdx] = pd.NumFuncs()
	}
}

func (t *textOrderState) BeginCounterDataFile(cdf string, cdr *decodecounter.CounterDataReader, dirIdx int) {
	dbgtrace(2, "visit counter data file %s dirIdx %d", cdf, dirIdx)
}

func (t *textOrderState) EndCounterDataFile(cdf string, cdr *decodecounter.CounterDataReader, dirIdx int) {
}

func (t *textOrderState) VisitFuncCounterData(data decodecounter.FuncPayload) {
	if nf, ok := t.pkm[data.PkgIdx]; !ok || data.FuncIdx > nf {
		warn("func payload inconsistency: id [p=%d,f=%d] nf=%d len(ctrs)=%d in VisitFuncCounterData, ignored", data.PkgIdx, data.FuncIdx, nf, len(data.Counters))
		return
	}
	key := pkfunc{pk: data.PkgIdx, fcn: data.FuncIdx}
	val, found := t.mm[key]
	if len(val.Counters) < len(data.Counters) {
		old := val.Counters
		val.Counters = t.AllocateCounters(len(data.Counters))
		copy(val.Counters, old)
	}
	if !found {
		val.PkgIdx = data.PkgIdx
		val.FuncIdx = data.FuncIdx
	}
	err, overflow := t.cm.MergeCounters(val.Counters, data.Counters)
	if err != nil {
		fatal("%v", err)
	}
	if overflow {
		warn("uint32 overflow during counter merge")
	}
	t.mm[key] = val
}

func (t *textOrderState) EndCounters() {
}

func (t *textOrderState) BeginPackage(pd *decodemeta.CoverageMetaDataDecoder, pkgIdx uint32) {
	t.pkgImportPath = pd.PackagePath()
	t.pkgName = pd.PackageName()
	t.packages++
}

func (t *textOrderState) EndPackage(pd *decodemeta.CoverageMetaDataDecoder, pkgIdx uint32) {
}

func (t *textOrderState) VisitFunc(pkgIdx uint32, fnIdx uint32, fd *coverage.FuncDesc) {
	t.functions++
	if fd.Lit && !*textorderliteralsflag {
		t.literalsSkipped++
		return
	}
	payload, haveCounters := t.mm[pkfunc{pk: pkgIdx, fcn: fnIdx}]
	if !haveCounters || len(payload.Counters) == 0 {
		return
	}
	score := t.scoreFunc(fd, payload.Counters)
	if score == 0 {
		return
	}
	t.functionsSeen++
	if score < *textorderminflag {
		return
	}
	t.funcs = append(t.funcs, textOrderFunc{
		symbol: t.symbolName(fd.Funcname),
		score:  score,
		seq:    len(t.funcs),
	})
}

func (t *textOrderState) scoreFunc(fd *coverage.FuncDesc, counters []uint32) uint64 {
	limit := len(fd.Units)
	if len(counters) < limit {
		limit = len(counters)
	}
	if limit == 0 {
		return 0
	}

	use := func(i int) bool {
		return fd.Units[i].Parent == 0
	}

	scoreUnit := func(i int) uint64 { return uint64(counters[i]) }

	var score uint64
	var anyPrimary bool
	scoreMode := *textorderscoreflag
	for i := 0; i < limit; i++ {
		if !use(i) {
			continue
		}
		anyPrimary = true
		c := scoreUnit(i)
		switch scoreMode {
		case "first":
			return c
		case "sum":
			score += c
		case "max":
			if c > score {
				score = c
			}
		}
	}
	if anyPrimary {
		return score
	}

	// Extremely defensive fallback: if all units are intraline, score all of
	// them rather than silently dropping the function.
	for i := 0; i < limit; i++ {
		c := scoreUnit(i)
		switch scoreMode {
		case "first":
			return c
		case "sum":
			score += c
		case "max":
			if c > score {
				score = c
			}
		}
	}
	return score
}

func (t *textOrderState) symbolName(funcName string) string {
	// Main packages are linked under the synthetic import path "main".
	pkgPath := t.pkgImportPath
	if t.pkgName == "main" {
		pkgPath = "main"
	}
	return pkgPath + "." + linkerFuncName(funcName)
}

func linkerFuncName(funcName string) string {
	// Coverage metadata records pointer receiver methods as "*T.M"; linker
	// symbols use "(*T).M". Value receiver methods and functions are already
	// in linker spelling.
	if strings.HasPrefix(funcName, "*") {
		if dot := strings.IndexByte(funcName, '.'); dot > 1 {
			return "(*" + funcName[1:dot] + ")." + funcName[dot+1:]
		}
	}
	return funcName
}

func (t *textOrderState) Finish() {
	sort.SliceStable(t.funcs, func(i, j int) bool {
		if t.funcs[i].score != t.funcs[j].score {
			return t.funcs[i].score > t.funcs[j].score
		}
		return t.funcs[i].seq < t.funcs[j].seq
	})

	out := os.Stdout
	if *textorderoutflag != "" {
		f, err := os.Create(*textorderoutflag)
		if err != nil {
			fatal("opening textorder output file %q: %v", *textorderoutflag, err)
		}
		defer func() {
			if err := f.Close(); err != nil {
				fatal("closing textorder output file %q: %v", *textorderoutflag, err)
			}
		}()
		out = f
	}
	for _, fn := range t.funcs {
		fmt.Fprintln(out, fn.symbol)
	}
	if *textorderstatsflag {
		fmt.Fprintf(os.Stderr, "covdata textorder stats:\n")
		fmt.Fprintf(os.Stderr, "  score: %s\n", *textorderscoreflag)
		fmt.Fprintf(os.Stderr, "  min: %d\n", *textorderminflag)
		fmt.Fprintf(os.Stderr, "  packages: %d\n", t.packages)
		fmt.Fprintf(os.Stderr, "  functions: %d\n", t.functions)
		fmt.Fprintf(os.Stderr, "  functions_seen: %d\n", t.functionsSeen)
		fmt.Fprintf(os.Stderr, "  literals_skipped: %d\n", t.literalsSkipped)
		fmt.Fprintf(os.Stderr, "  emitted: %d\n", len(t.funcs))
	}
}
