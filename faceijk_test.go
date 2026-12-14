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

package h3

import (
	"errors"
	"math"
	"math/rand"
	"testing"
)

// farCoord is far beyond maxFaceCoord and stays out of range even after the
// aperture-7 reductions, so it deterministically trips faceIjkToH3's guards.
const farCoord = 1 << 20

// TestVec3ToHex2dFaceCenter covers the r < epsilon special case: a point exactly
// at a face's center point projects to the hex2d origin of that face. Real
// geographic inputs cannot reproduce this through LatLngToCell because the
// deg->rad->vec3 round-trip never lands within epsilon of a center, so the
// branch is exercised here against the raw center vectors.
func TestVec3ToHex2dFaceCenter(t *testing.T) {
	t.Parallel()

	for f := range faceCenterPoint {
		face, v := faceCenterPoint[f].toHex2d(0)
		if face != f {
			t.Fatalf("face center %d: closest face = %d, want %d", f, face, f)
		}

		if v.x != 0 || v.y != 0 {
			t.Fatalf("face center %d: hex2d = (%v, %v), want (0, 0)", f, v.x, v.y)
		}
	}
}

// TestFaceIjkToH3OutOfRange covers the defensive overflow guards. Face IJK
// coordinates beyond maxFaceCoord cannot encode a valid cell, so faceIjkToH3
// reports ErrFailed for both the resolution-0 path and the finer-resolution
// path (after the aperture-7 reductions). These guards are unreachable from
// LatLngToCell with valid finite input.
func TestFaceIjkToH3OutOfRange(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		giveRes int
	}{
		"resolution_0":     {giveRes: 0},
		"finer_resolution": {giveRes: 1},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fijk := faceIJK{face: 0, coord: coordIJK{i: farCoord}}

			got, err := fijk.toH3(tt.giveRes)
			if !errors.Is(err, ErrFailed) {
				t.Fatalf("faceIjkToH3 res %d: err = %v, want ErrFailed", tt.giveRes, err)
			}

			if got != 0 {
				t.Fatalf("faceIjkToH3 res %d: cell = %#x, want 0", tt.giveRes, uint64(got))
			}
		})
	}
}

// toH3Stepwise encodes fijk one resolution at a time, rounding to each parent
// as it goes. It is the definition toH3 must reproduce: toH3 takes several
// digits at a time from a table instead.
func toH3Stepwise(fijk faceIJK, res int) (Cell, error) {
	cell := Cell(h3Init)
	cell |= Cell(cellMode) << modeOffset
	cell |= Cell(res) << resolutionOffset

	ijk := fijk.coord

	for digitRes := res; digitRes > 0; digitRes-- {
		child := ijk

		var center coordIJK

		if isResClassIII(digitRes) {
			ijk = ijk.upAp7()
			center = ijk.downAp7()
		} else {
			ijk = ijk.upAp7r()
			center = ijk.downAp7r()
		}

		cell = cell.setIndexDigit(digitRes, child.sub(center).toDigit())
	}

	if ijk.i > maxFaceCoord || ijk.j > maxFaceCoord || ijk.k > maxFaceCoord {
		return 0, ErrFailed
	}

	rotation := faceIjkBaseCells[fijk.face][ijk.i][ijk.j][ijk.k]
	cell |= Cell(rotation.baseCell) << baseCellOffset

	if isBaseCellPentagon[rotation.baseCell] {
		if cell.leadingNonZeroDigit() == kAxesDigit {
			offsets := baseCellCWOffsetPent[rotation.baseCell]
			if offsets[0] == fijk.face || offsets[1] == fijk.face {
				cell = cell.rotate60cw()
			} else {
				cell = cell.rotate60ccw()
			}
		}

		for range rotation.ccwRot60 {
			cell = cell.rotatePent60ccw()
		}
	} else if rotation.ccwRot60 != 0 {
		cell = cell.rotate60ccwBy(rotation.ccwRot60)
	}

	return cell, nil
}

// assertToH3MatchesStepwise fails the test unless toH3 and toH3Stepwise agree
// on the cell and the error for fijk at res. It returns the error they share.
func assertToH3MatchesStepwise(t *testing.T, fijk faceIJK, res int) error {
	t.Helper()

	got, gotErr := fijk.toH3(res)
	want, wantErr := toH3Stepwise(fijk, res)

	if got != want || !errors.Is(gotErr, wantErr) {
		t.Fatalf("toH3(%+v, %d) = %#x (%v), stepwise %#x (%v)",
			fijk, res, uint64(got), gotErr, uint64(want), wantErr)
	}

	return gotErr
}

// TestFaceIjkToH3MatchesStepwise checks the table-driven encoding against the
// digit-at-a-time one it replaces.
func TestFaceIjkToH3MatchesStepwise(t *testing.T) {
	t.Parallel()

	// Every residue class of the table at every resolution, once with both
	// axial components non-negative and once straddling zero, so the residue
	// of a negative component is covered too.
	t.Run("every_residue", func(t *testing.T) {
		t.Parallel()

		const straddle = digitStepModulus / 2

		for res := range MaxResolution + 1 {
			for index := range digitStepModulus * digitStepModulus {
				coord := coordIJK{i: index / digitStepModulus, j: index % digitStepModulus}
				face := index % NumIcosaFaces

				for _, giveCoord := range []coordIJK{coord, coord.add(coordIJK{k: straddle}).normalize()} {
					err := assertToH3MatchesStepwise(t, faceIJK{face: face, coord: giveCoord}, res)

					// From this resolution on these coordinates sit within a
					// base cell of the face center, so the comparison is of
					// cells and not of failures.
					if res >= digitStepResolutions && err != nil {
						t.Fatalf("toH3(%+v, %d): unexpected error %v", giveCoord, res, err)
					}
				}
			}
		}
	})

	// Every coordinate around the face center, in range or not, at the
	// resolutions with fewer digits than a table entry holds.
	t.Run("coarse_resolutions", func(t *testing.T) {
		t.Parallel()

		const span = 25

		for res := range digitStepResolutions {
			for face := range NumIcosaFaces {
				for axialI := -span; axialI <= span; axialI++ {
					for axialJ := -span; axialJ <= span; axialJ++ {
						coord := coordIJK{i: axialI, j: axialJ}.normalize()
						_ = assertToH3MatchesStepwise(t, faceIJK{face: face, coord: coord}, res)
					}
				}
			}
		}
	})

	// Coordinates as LatLngToCell produces them, across every face, base cell
	// rotation and pentagon.
	t.Run("random_points", func(t *testing.T) {
		t.Parallel()

		const (
			seed       = 2
			iterations = 20000
		)

		rng := rand.New(rand.NewSource(seed))

		for range iterations {
			// Uniform on the sphere, so the polar pentagons get their share.
			lat := math.Asin(2*rng.Float64() - 1)
			lng := (2*rng.Float64() - 1) * math.Pi
			vec := latLngToVec3(lat, lng)

			for res := range MaxResolution + 1 {
				if err := assertToH3MatchesStepwise(t, vec.toFaceIjk(res), res); err != nil {
					t.Fatalf("toH3 at (%v, %v) res %d: unexpected error %v", lat, lng, res, err)
				}
			}
		}
	})
}

// TestIcosahedronFacesKnown ports the testGetIcosahedronFaces.c regression cases:
// single-face and multi-face hexagons, and pentagons at several resolutions.
func TestIcosahedronFacesKnown(t *testing.T) {
	t.Parallel()

	validFaces := func(t *testing.T, c Cell) []int {
		t.Helper()

		faces, err := c.IcosahedronFaces()
		if err != nil {
			t.Fatalf("IcosahedronFaces(%015x): %v", uint64(c), err)
		}

		for _, face := range faces {
			if face < 0 || face > 19 {
				t.Fatalf("face %d out of range for %015x", face, uint64(c))
			}
		}

		return faces
	}

	t.Run("single_face_hexes", func(t *testing.T) {
		t.Parallel()

		// Base cell 16 sits at the center of an icosahedron face, so all of its
		// children share that single face.
		baseCell16 := setH3Index(0, 16, centerDigit)
		for _, childRes := range []int{2, 3} {
			children, err := baseCell16.Children(childRes)
			if err != nil {
				t.Fatalf("Children(%d): %v", childRes, err)
			}

			for _, child := range children {
				if got := validFaces(t, child); len(got) != 1 {
					t.Fatalf("child %015x: got %d faces, want 1", uint64(child), len(got))
				}
			}
		}
	})

	t.Run("hexagon_with_edge_vertices", func(t *testing.T) {
		t.Parallel()
		// Class II pentagon neighbor: one face, two adjacent vertices on an edge.
		if got := validFaces(t, CellFromString("821c37fffffffff")); len(got) != 1 {
			t.Fatalf("got %d faces, want 1", len(got))
		}
	})

	t.Run("hexagon_with_distortion", func(t *testing.T) {
		t.Parallel()
		// Class III pentagon neighbor: distortion spans two faces.
		if got := validFaces(t, CellFromString("831c06fffffffff")); len(got) != 2 {
			t.Fatalf("got %d faces, want 2", len(got))
		}
	})

	t.Run("hexagon_crossing_faces", func(t *testing.T) {
		t.Parallel()
		// Class II hexagon with two vertices on an edge.
		if got := validFaces(t, CellFromString("821ce7fffffffff")); len(got) != 2 {
			t.Fatalf("got %d faces, want 2", len(got))
		}
	})

	t.Run("pentagons", func(t *testing.T) {
		t.Parallel()
		// Class III (res 1), Class II (res 2), and res 15 pentagons on base cell 4.
		for _, res := range []int{1, 2, 15} {
			pentagon := setH3Index(res, 4, centerDigit)
			if !pentagon.IsPentagon() {
				t.Fatalf("setH3Index(%d,4,0) is not a pentagon", res)
			}

			if got := validFaces(t, pentagon); len(got) != 5 {
				t.Fatalf("res %d pentagon: got %d faces, want 5", res, len(got))
			}
		}
	})

	t.Run("base_cell_hexagons", func(t *testing.T) {
		t.Parallel()

		for bc := range NumBaseCells {
			if isBaseCellPentagon[bc] {
				continue
			}

			baseCell := setH3Index(0, bc, centerDigit)
			if got := validFaces(t, baseCell); len(got) < 1 {
				t.Fatalf("base cell %d: got no faces", bc)
			}
		}
	})
}

// TestIcosahedronFacesInvalid covers the defensive error paths: an out-of-range
// base cell (projection failure) and a malformed index whose vertices span more
// faces than the maximum (the hash-set overflow guard).
func TestIcosahedronFacesInvalid(t *testing.T) {
	t.Parallel()

	corrupt := CellFromString("8928308280fffff").setBaseCell(NumBaseCells)
	if _, err := corrupt.IcosahedronFaces(); !errors.Is(err, ErrCellInvalid) {
		t.Fatalf("corrupt base cell: got %v, want ErrCellInvalid", err)
	}

	overflow := Cell(0x08191d58a34080d2)
	if _, err := overflow.IcosahedronFaces(); !errors.Is(err, ErrFailed) {
		t.Fatalf("face-count overflow: got %v, want ErrFailed", err)
	}
}

// TestToVec3SubstrateClassIII covers the substrate aperture-7 branch that only
// fires for a hand-built odd-resolution substrate grid: H3's own builders bump
// res to Class II first, so no public call reaches it. The projected point must
// still land on the unit sphere.
func TestToVec3SubstrateClassIII(t *testing.T) {
	t.Parallel()

	const classIIIRes = 1 // odd => Class III
	if !isResClassIII(classIIIRes) {
		t.Fatalf("res %d should be Class III", classIIIRes)
	}

	point := vec2d{x: 0.5, y: 0.5}.toVec3(0, classIIIRes, true)

	mag := math.Sqrt(point.x*point.x + point.y*point.y + point.z*point.z)
	if math.Abs(mag-1) > epsilon {
		t.Fatalf("substrate Class III point off the unit sphere: mag=%v", mag)
	}
}
