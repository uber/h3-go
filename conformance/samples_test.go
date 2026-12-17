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
	"fmt"
	"os"
	"slices"
	"strconv"
	"testing"

	"github.com/uber/h3-go/v4"
)

// samplesMaxCountEnv names the environment variable that raises the largest
// sample tier the sampled digest test recomputes at each resolution too fine
// to enumerate. The file goes to one million cells per resolution.
const samplesMaxCountEnv = "H3_CONFORMANCE_SAMPLES_MAXCOUNT"

// defaultSamplesMaxCount is the largest tier checked without the environment
// variable.
const defaultSamplesMaxCount = 10_000

// Sampling parameters, as README.md "digests/samples.jsonl" states them.
const (
	samplePentagonDisk = 3
	sampleKinds        = 8
	sampleKindEdge     = 0
	sampleKindPentagon = 1
)

// sampleChunkSize is how many subjects are digested as one chunk.
const sampleChunkSize = 1024

// samplesMaxCount returns the largest tier to recompute.
func samplesMaxCount(t *testing.T) int64 {
	t.Helper()

	value := os.Getenv(samplesMaxCountEnv)
	if value == "" {
		return defaultSamplesMaxCount
	}

	count, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		t.Fatalf("%s=%q: %v", samplesMaxCountEnv, value, err)
	}

	return count
}

// crossesFaces reports whether a cell intersects more than one icosahedron
// face.
func crossesFaces(cell h3.Cell) bool {
	return len(must(cell.IcosahedronFaces())) > 1
}

// sortedChildren returns a cell's children at res in ascending order.
func sortedChildren(cell h3.Cell, res int) []h3.Cell {
	children := must(cell.Children(res))
	slices.Sort(children)

	return children
}

// sampler draws the subjects of one resolution's sample stream.
type sampler struct {
	rng *splitmix64
	// edgeBaseCells are the base cells that intersect more than one face, in
	// ascending order.
	edgeBaseCells []h3.Cell
	res           int
}

// newSampler returns the sampler of a resolution, seeded as the README
// states.
func newSampler(seed uint64, res int) *sampler {
	edgeBaseCells := slices.DeleteFunc(must(h3.Res0Cells()), func(cell h3.Cell) bool { return !crossesFaces(cell) })
	slices.Sort(edgeBaseCells)

	return &sampler{rng: &splitmix64{state: seed + uint64(res)}, edgeBaseCells: edgeBaseCells, res: res}
}

// pentagonDisks returns the fixed head of the stream: every cell within
// samplePentagonDisk of each pentagon, pentagon by pentagon.
func (s *sampler) pentagonDisks() []h3.Cell {
	pentagons := must(h3.Pentagons(s.res))
	slices.Sort(pentagons)

	var cells []h3.Cell

	for _, pentagon := range pentagons {
		disk := must(pentagon.GridDisk(samplePentagonDisk))
		slices.Sort(disk)
		cells = append(cells, disk...)
	}

	return cells
}

// edgeWalk descends from a base cell that crosses a face edge, at each
// resolution stepping to a child that crosses one too, or to any child when
// none does.
func (s *sampler) edgeWalk() h3.Cell {
	cell := s.edgeBaseCells[s.rng.drawN(len(s.edgeBaseCells))]

	for res := 1; res <= s.res; res++ {
		children := sortedChildren(cell, res)

		crossing := slices.DeleteFunc(slices.Clone(children), func(child h3.Cell) bool { return !crossesFaces(child) })
		if len(crossing) > 0 {
			children = crossing
		}

		cell = children[s.rng.drawN(len(children))]
	}

	return cell
}

// pentagonDescent starts at a pentagon of a coarser resolution and steps to a
// uniformly drawn child down to the sampled resolution.
func (s *sampler) pentagonDescent() h3.Cell {
	startRes := s.rng.drawN(s.res)
	pentagons := must(h3.Pentagons(startRes))
	slices.Sort(pentagons)

	cell := pentagons[s.rng.drawN(len(pentagons))]

	for res := startRes + 1; res <= s.res; res++ {
		children := sortedChildren(cell, res)
		cell = children[s.rng.drawN(len(children))]
	}

	return cell
}

// draw returns the next drawn subject.
func (s *sampler) draw() h3.Cell {
	switch s.rng.drawN(sampleKinds) {
	case sampleKindEdge:
		return s.edgeWalk()
	case sampleKindPentagon:
		return s.pentagonDescent()
	default:
		return h3.Cell(int64(s.rng.drawValidCell(s.res)))
	}
}

// sampleCells returns the first count subjects of a resolution's stream. A
// call the sampling procedure does not allow to fail is reported as an error
// rather than a panic.
func sampleCells(seed uint64, res int, count int64) (cells []h3.Cell, err error) {
	defer func() {
		if failure := recover(); failure != nil {
			cells, err = nil, fmt.Errorf("sampling failed: %v", failure)
		}
	}()

	source := newSampler(seed, res)
	cells = source.pentagonDisks()

	for int64(len(cells)) < count {
		cells = append(cells, source.draw())
	}

	return cells[:count], nil
}

// TestSampleDigests recomputes the per-cell streams over the first Count
// subjects of each sampled resolution and compares their digests.
func TestSampleDigests(t *testing.T) {
	t.Parallel()

	seed := loadSuite(t).Generator.Seed
	maxCount := samplesMaxCount(t)

	runGroup(t, "digests/samples", func(t *testing.T, record SampleDigestsRecord) {
		t.Helper()

		if record.Count > maxCount {
			t.Skipf("count %d is above %s=%d", record.Count, samplesMaxCountEnv, maxCount)
		}

		cells, err := sampleCells(seed, record.Res, record.Count)
		if err != nil {
			t.Fatal(err)
		}

		numChunks := (len(cells) + sampleChunkSize - 1) / sampleChunkSize

		count, got, err := digestChunks(record.Res, numChunks, func(index int) []h3.Cell {
			start := index * sampleChunkSize

			return cells[start:min(start+sampleChunkSize, len(cells))]
		})
		if err != nil {
			t.Fatal(err)
		}

		compareDigests(t, count, got, record.Count, record.Digests)
	})
}
