/*
 * Copyright 2026 Uber Technologies, Inc.
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *         http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package conformance

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/uber/h3-go/v4"
)

// digestsMaxResEnv names the environment variable that raises the finest
// resolution the digest tests enumerate. The files go to resolution 8, which
// takes hours, so the default stops where a race-detector run still takes
// seconds.
const digestsMaxResEnv = "H3_CONFORMANCE_DIGESTS_MAXRES"

// defaultDigestsMaxRes is the finest resolution checked without the
// environment variable.
const defaultDigestsMaxRes = 3

// polygonsMaxRes is the finest resolution that has the polygons stream, and
// polygonsFillStep is how many resolutions finer each polygon is filled, as
// README.md fixes them.
const (
	polygonsMaxRes   = 2
	polygonsFillStep = 2
)

// polygonFactors scale a cell boundary about its center for the polygons
// stream, and containmentModes are the fills taken of each, in line order.
var (
	polygonFactors   = []float64{0.8, 1.2}   //nolint:gochecknoglobals // fixed by the format
	containmentModes = []h3.ContainmentMode{ //nolint:gochecknoglobals // fixed by the format
		h3.ContainmentCenter, h3.ContainmentFull,
		h3.ContainmentOverlapping, h3.ContainmentOverlappingBbox,
	}
)

// digestsMaxRes returns the finest resolution to enumerate.
func digestsMaxRes(t *testing.T) int {
	t.Helper()

	value := os.Getenv(digestsMaxResEnv)
	if value == "" {
		return defaultDigestsMaxRes
	}

	res, err := strconv.Atoi(value)
	if err != nil {
		t.Fatalf("%s=%q: %v", digestsMaxResEnv, value, err)
	}

	return res
}

// digestChunkStep is how many resolutions below a chunk's ancestor the cells
// of one chunk are: a chunk of the grid is the descendants of one cell that
// much coarser, at most 2,401 cells, so that the text of the chunks being
// computed at once stays small.
const digestChunkStep = 4

// chunkText is the text one chunk of cells adds to each stream.
type chunkText struct {
	text  map[string][]byte
	err   error
	count int
}

// chunkStreams runs every stream over the cells a chunk yields. A call the
// stream definition does not allow to fail is reported as an error rather
// than a panic.
func chunkStreams(cells func() []h3.Cell, res int, names []string) (part chunkText) {
	defer func() {
		if failure := recover(); failure != nil {
			part = chunkText{err: fmt.Errorf("stream computation failed: %v", failure)}
		}
	}()

	writer := &lineWriter{text: make(map[string][]byte, len(names))}
	chunk := cells()

	for _, cell := range chunk {
		digestCell(writer, cell, res)
	}

	return chunkText{text: writer.text, count: len(chunk)}
}

// digestChunks runs every stream over the cells of numChunks consecutive
// chunks and returns how many cells there were and the hex digest of each
// stream by name. A stream's digest is over its whole text in chunk order, so
// the text of the chunks is computed in parallel and hashed in order, the
// streams of a chunk side by side.
func digestChunks(res, numChunks int, chunk func(index int) []h3.Cell) (int64, map[string]string, error) {
	names := streamsAt(res)
	hashes := make(map[string]hash.Hash, len(names))

	for _, name := range names {
		hashes[name] = sha256.New()
	}

	// Each chunk is a future, queued in order; the queue's capacity bounds
	// how many are computed ahead of the hashing.
	futures := make(chan chan chunkText, 2*runtime.GOMAXPROCS(0))

	var failed atomic.Bool

	go func() {
		defer close(futures)

		for index := range numChunks {
			future := make(chan chunkText, 1)
			futures <- future

			go func() {
				if failed.Load() {
					future <- chunkText{}

					return
				}

				future <- chunkStreams(func() []h3.Cell { return chunk(index) }, res, names)
			}()
		}
	}()

	var (
		count int64
		err   error
	)

	for future := range futures {
		part := <-future

		// After a failure the remaining futures are only drained.
		if err != nil {
			continue
		}

		if part.err != nil {
			err = part.err

			failed.Store(true)

			continue
		}

		count += int64(part.count)

		var wait sync.WaitGroup

		for name, text := range part.text {
			wait.Add(1)

			go func() {
				defer wait.Done()

				hashes[name].Write(text)
			}()
		}

		wait.Wait()
	}

	if err != nil {
		return 0, nil, err
	}

	digests := make(map[string]string, len(names))
	for name, digest := range hashes {
		digests[name] = hex.EncodeToString(digest.Sum(nil))
	}

	return count, digests, nil
}

// digestResolution runs every stream over every cell of a resolution in
// ascending order, which is base-cell order and then digit order.
func digestResolution(res int) (int64, map[string]string, error) {
	chunkRes := max(0, res-digestChunkStep)

	baseCells, err := h3.Res0Cells()
	if err != nil {
		return 0, nil, fmt.Errorf("Res0Cells(): %w", err)
	}

	slices.Sort(baseCells)

	var ancestors []h3.Cell

	for _, base := range baseCells {
		cells, err := base.Children(chunkRes)
		if err != nil {
			return 0, nil, fmt.Errorf("Children(%s, %d): %w", base, chunkRes, err)
		}

		slices.Sort(cells)
		ancestors = append(ancestors, cells...)
	}

	return digestChunks(res, len(ancestors), func(index int) []h3.Cell {
		cells := must(ancestors[index].Children(res))
		slices.Sort(cells)

		return cells
	})
}

// TestResolutionDigests enumerates every cell of each resolution up to the
// limit, in parallel, and compares the digest of each stream with the record.
func TestResolutionDigests(t *testing.T) {
	t.Parallel()

	maxRes := digestsMaxRes(t)

	runGroup(t, "digests/resolutions", func(t *testing.T, record ResolutionDigestsRecord) {
		t.Helper()

		if record.Res > maxRes {
			t.Skipf("resolution %d is above %s=%d", record.Res, digestsMaxResEnv, maxRes)
		}

		count, got, err := digestResolution(record.Res)
		if err != nil {
			t.Fatal(err)
		}

		compareDigests(t, count, got, record.Count, record.Digests)
	})
}

// TestResolutionCounts checks, for every resolution with a digest record,
// that NumCells is the record's count and that Pentagons returns that
// resolution's twelve pentagons in ascending order. Neither enumerates the
// grid, so no resolution is skipped.
func TestResolutionCounts(t *testing.T) {
	t.Parallel()

	runGroup(t, "digests/resolutions", func(t *testing.T, record ResolutionDigestsRecord) {
		t.Helper()

		if got := h3.NumCells(record.Res); int64(got) != record.Count {
			t.Errorf("NumCells(%d) = %d, want %d", record.Res, got, record.Count)
		}

		pentagons, err := h3.Pentagons(record.Res)
		if err != nil {
			t.Fatalf("Pentagons(%d): %v", record.Res, err)
		}

		if len(pentagons) != h3.NumPentagons || !slices.IsSorted(pentagons) {
			t.Fatalf("Pentagons(%d) = %v, want %d cells in ascending order", record.Res, pentagons, h3.NumPentagons)
		}

		for _, pentagon := range pentagons {
			if !pentagon.IsValid() || !pentagon.IsPentagon() || pentagon.Resolution() != record.Res {
				t.Errorf("Pentagons(%d) contains %s, which is not a valid pentagon at that resolution", record.Res, pentagon)
			}
		}
	})
}

// compareDigests compares a computed count and digests with a record's.
func compareDigests(t *testing.T, count int64, got map[string]string, wantCount int64, want map[string]string) {
	t.Helper()

	if count != wantCount {
		t.Errorf("enumerated %d cells, want %d", count, wantCount)
	}

	if len(got) != len(want) {
		t.Errorf("record has %d streams, runner computes %d", len(want), len(got))
	}

	for name, digest := range got {
		if digest != want[name] {
			t.Errorf("%s digest = %s, want %s", name, digest, want[name])
		}
	}
}

// streams lists the digest streams in key order; polygons exists only up
// to polygonsMaxRes.
var streams = []string{ //nolint:gochecknoglobals // fixed by the format
	"cells", "children", "compact", "disks", "distances", "edges",
	"inspection", "localIj", "parents", "polygons", "rings", "roundTrip", "vertexes",
}

// streamsAt returns the stream names that exist at a resolution.
func streamsAt(res int) []string {
	if res <= polygonsMaxRes {
		return streams
	}

	return slices.DeleteFunc(slices.Clone(streams), func(name string) bool { return name == "polygons" })
}

// lineWriter builds one text line and appends it to a stream's text.
type lineWriter struct {
	text map[string][]byte
	line strings.Builder
}

// start begins a line with the subject cell.
func (w *lineWriter) start(cell h3.Cell) {
	w.line.Reset()
	w.line.WriteString(cell.String())
}

// field appends one space-separated field.
func (w *lineWriter) field(text string) {
	w.line.WriteByte(' ')
	w.line.WriteString(text)
}

// index appends an index's canonical string.
func (w *lineWriter) index(index interface{ String() string }) {
	w.field(index.String())
}

// indexResult appends an index's canonical string, or the error's name.
func (w *lineWriter) indexResult(index interface{ String() string }, err error) {
	if err != nil {
		w.field(ErrorName(err))

		return
	}

	w.index(index)
}

// integer appends a decimal integer.
func (w *lineWriter) integer(value int) {
	w.field(strconv.Itoa(value))
}

// result appends a decimal integer, or the error's name.
func (w *lineWriter) result(value int, err error) {
	if err != nil {
		w.field(ErrorName(err))

		return
	}

	w.integer(value)
}

// cellSet appends distinct cells in ascending order and returns them.
func (w *lineWriter) cellSet(cells []h3.Cell) []h3.Cell {
	slices.Sort(cells)
	cells = slices.Compact(cells)

	for _, cell := range cells {
		w.index(cell)
	}

	return cells
}

// finish terminates the line and appends it to the named stream.
func (w *lineWriter) finish(stream string) {
	w.line.WriteByte('\n')
	w.text[stream] = append(w.text[stream], w.line.String()...)
}

// digestCell appends one cell's line to every stream.
func digestCell(w *lineWriter, cell h3.Cell, res int) {
	w.start(cell)
	w.finish("cells")

	parent0 := must(cell.Parent(0))

	w.start(cell)

	for parentRes := res - 1; parentRes >= 0; parentRes-- {
		w.index(must(cell.Parent(parentRes)))
	}

	w.finish("parents")

	w.start(cell)
	w.indexResult(cell.CenterChild(res + 1))
	w.result(cell.ChildrenSize(res + 1))

	pos := must(cell.ChildPos(0))
	w.integer(pos)
	w.index(must(parent0.ChildPosToCell(pos, res)))
	w.finish("children")

	w.start(cell)
	w.integer(cell.BaseCellNumber())
	w.integer(boolInt(cell.IsPentagon()))
	w.integer(boolInt(cell.IsResClassIII()))

	faces := must(cell.IcosahedronFaces())
	slices.Sort(faces)

	for _, face := range faces {
		w.integer(face)
	}

	w.finish("inspection")

	var disk3 []h3.Cell

	w.start(cell)

	for k := 1; k <= 3; k++ {
		if k > 1 {
			w.field("|")
		}

		disk := w.cellSet(must(cell.GridDisk(k)))
		if k == 3 {
			disk3 = disk
		}
	}

	w.finish("disks")

	w.start(cell)

	for k := 1; k <= 3; k++ {
		if k > 1 {
			w.field("|")
		}

		w.cellSet(must(cell.GridRing(k)))
	}

	w.finish("rings")

	w.start(cell)

	for _, other := range disk3 {
		w.result(cell.GridDistance(other))
	}

	w.finish("distances")

	w.start(cell)

	edges := must(cell.DirectedEdges())
	slices.Sort(edges)

	for _, edge := range edges {
		w.index(edge)
		w.index(must(edge.Destination()))
	}

	w.field("|")

	disk1 := must(cell.GridDisk(1))
	slices.Sort(disk1)

	for _, other := range slices.Compact(disk1) {
		neighbor, err := cell.IsNeighbor(other)
		w.result(boolInt(neighbor), err)
	}

	w.finish("edges")

	w.start(cell)

	vertexes := must(cell.Vertexes())
	slices.Sort(vertexes)

	for _, vertex := range vertexes {
		w.index(vertex)
	}

	w.finish("vertexes")

	w.start(cell)

	origin := parent0
	if res > 0 {
		origin = must(parent0.CenterChild(res))
	}

	if ij, err := h3.CellToLocalIJ(origin, cell); err != nil {
		w.field(ErrorName(err))
	} else {
		w.integer(ij.I)
		w.integer(ij.J)
	}

	w.finish("localIj")

	w.start(cell)

	if children, err := cell.Children(res + 1); err != nil {
		w.field(ErrorName(err))
	} else {
		slices.Sort(children)
		w.cellSet(must(h3.CompactCells(children[:len(children)-1])))
	}

	w.finish("compact")

	w.start(cell)
	w.index(must(h3.LatLngToCell(must(cell.LatLng()), res)))
	w.finish("roundTrip")

	if res <= polygonsMaxRes {
		w.start(cell)

		for factorIndex, factor := range polygonFactors {
			polygon := scaledPolygon(cell, factor)

			for modeIndex, mode := range containmentModes {
				if factorIndex > 0 || modeIndex > 0 {
					w.field("|")
				}

				w.cellSet(must(h3.PolygonToCellsExperimental(polygon, res+polygonsFillStep, mode)))
			}
		}

		w.finish("polygons")
	}
}

// scaledPolygon returns the cell's boundary scaled about its center by
// factor, computed in degrees as README.md "regions/polygons.jsonl" states.
func scaledPolygon(cell h3.Cell, factor float64) h3.GeoPolygon {
	center := must(cell.LatLng())
	boundary := must(cell.Boundary())
	loop := make(h3.GeoLoop, len(boundary))

	for i, vertex := range boundary {
		loop[i] = h3.LatLng{
			Lat: center.Lat + factor*(vertex.Lat-center.Lat),
			Lng: wrapDegrees(center.Lng + factor*wrapDegrees(vertex.Lng-center.Lng)),
		}
	}

	return h3.GeoPolygon{GeoLoop: loop}
}

// wrapDegrees brings a longitude difference back into [-180, 180].
func wrapDegrees(lng float64) float64 {
	switch {
	case lng > 180:
		return lng - 360
	case lng < -180:
		return lng + 360
	default:
		return lng
	}
}

// must panics on an error from a call that the stream definition does not
// allow to fail; chunkStreams turns the panic into an error.
func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}

	return value
}

// boolInt is 1 for true and 0 for false, as C returns booleans.
func boolInt(value bool) int {
	if value {
		return 1
	}

	return 0
}
