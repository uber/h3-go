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
		cell = rotate60ccwByDigit(cell, rotation.ccwRot60)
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

// rotate60ccwByDigit rotates cell 60° counterclockwise rotations times, one
// resolution digit and one rotation at a time. It is the reference for
// rotate60ccwBy.
func rotate60ccwByDigit(cell Cell, rotations int) Cell {
	for range rotations {
		for res := 1; res <= MaxResolution; res++ {
			cell = cell.setIndexDigit(res, rotate60ccw(indexDigit(cell, res)))
		}
	}

	return cell
}

func TestRotate60ccwBy(t *testing.T) {
	t.Parallel()

	t.Run("every digit value at every resolution", func(t *testing.T) {
		t.Parallel()

		for rotations := range 6 {
			for res := 1; res <= MaxResolution; res++ {
				for digit := range numDigits + 1 {
					give := Cell(h3Init).setIndexDigit(res, digit)

					got := give.rotate60ccwBy(rotations)
					want := rotate60ccwByDigit(give, rotations)

					if got != want {
						t.Fatalf("rotate60ccwBy(%#x, %d) = %#x, want %#x",
							uint64(give), rotations, uint64(got), uint64(want))
					}
				}
			}
		}
	})

	t.Run("random bit patterns", func(t *testing.T) {
		t.Parallel()

		random := rand.New(rand.NewSource(1))

		for range 200_000 {
			give := Cell(random.Uint64())
			rotations := random.Intn(6)

			got := give.rotate60ccwBy(rotations)
			want := rotate60ccwByDigit(give, rotations)

			if got != want {
				t.Fatalf("rotate60ccwBy(%#x, %d) = %#x, want %#x",
					uint64(give), rotations, uint64(got), uint64(want))
			}
		}
	})
}

// toCoordIJKBranching is toCoordIJK as a tree of comparisons, the reference
// for the arithmetic form. It converts a 2D Hex coordinate (Cartesian, on a face) into the
// nearest hexagon's normalized IJK coordinate. The rounding logic selects the
// containing hex cell, and the sign-folding handles the three 120°-symmetric
// sectors when x or y is negative.
func toCoordIJKBranching(v vec2d) coordIJK {
	var h coordIJK

	h.k = 0

	a1 := math.Abs(v.x)
	a2 := math.Abs(v.y)

	x2 := a2 * mRSin60
	x1 := a1 + x2/2.0

	m1 := int(x1)
	m2 := int(x2)

	r1 := x1 - float64(m1)
	r2 := x2 - float64(m2)

	if r1 < 0.5 {
		if r1 < 1.0/3.0 {
			if r2 < (1.0+r1)/2.0 {
				h.i = m1
				h.j = m2
			} else {
				h.i = m1
				h.j = m2 + 1
			}
		} else {
			if r2 < (1.0 - r1) {
				h.j = m2
			} else {
				h.j = m2 + 1
			}

			if (1.0-r1) <= r2 && r2 < (2.0*r1) {
				h.i = m1 + 1
			} else {
				h.i = m1
			}
		}
	} else {
		if r1 < 2.0/3.0 {
			if r2 < (1.0 - r1) {
				h.j = m2
			} else {
				h.j = m2 + 1
			}

			if (2.0*r1-1.0) < r2 && r2 < (1.0-r1) {
				h.i = m1
			} else {
				h.i = m1 + 1
			}
		} else {
			if r2 < (r1 / 2.0) {
				h.i = m1 + 1
				h.j = m2
			} else {
				h.i = m1 + 1
				h.j = m2 + 1
			}
		}
	}

	if v.x < 0.0 {
		if h.j%2 == 0 {
			axisi := h.j / 2
			diff := h.i - axisi
			h.i -= 2 * diff
		} else {
			axisi := (h.j + 1) / 2
			diff := h.i - axisi
			h.i -= 2*diff + 1
		}
	}

	if v.y < 0.0 {
		h.i -= (2*h.j + 1) / 2
		h.j = -h.j
	}

	return h.normalize()
}

func TestToCoordIJKMatchesBranching(t *testing.T) {
	t.Parallel()

	assertMatches := func(t *testing.T, give vec2d) {
		t.Helper()

		got := give.toCoordIJK()
		want := toCoordIJKBranching(give)

		if got != want {
			t.Fatalf("toCoordIJK(%v) = %+v, want %+v", give, got, want)
		}
	}

	t.Run("fractions on and beside every edge", func(t *testing.T) {
		t.Parallel()

		// Multiples of a sixth of the skewed axes land on every threshold the
		// rounding compares against; the neighbors one float away land on
		// either side of it.
		const sixths = 6

		for stepI := -3 * sixths; stepI <= 3*sixths; stepI++ {
			for stepJ := -3 * sixths; stepJ <= 3*sixths; stepJ++ {
				skewI := float64(stepI) / sixths
				skewJ := float64(stepJ) / sixths
				exact := vec2d{x: skewI - skewJ/2.0, y: skewJ / mRSin60}

				for _, x := range []float64{math.Nextafter(exact.x, math.Inf(-1)), exact.x, math.Nextafter(exact.x, math.Inf(1)), -exact.x} {
					for _, y := range []float64{math.Nextafter(exact.y, math.Inf(-1)), exact.y, math.Nextafter(exact.y, math.Inf(1)), -exact.y} {
						assertMatches(t, vec2d{x: x, y: y})
					}
				}
			}
		}
	})

	t.Run("a fine grid around the origin", func(t *testing.T) {
		t.Parallel()

		const (
			steps = 1200
			scale = 1.0 / 256
		)

		for stepX := -steps; stepX <= steps; stepX++ {
			for stepY := -steps; stepY <= steps; stepY++ {
				assertMatches(t, vec2d{x: float64(stepX) * scale, y: float64(stepY) * scale})
			}
		}
	})

	t.Run("random points at every scale", func(t *testing.T) {
		t.Parallel()

		random := rand.New(rand.NewSource(1))

		for range 2_000_000 {
			scale := math.Pow(mSqrt7, float64(random.Intn(MaxResolution+2)))
			assertMatches(t, vec2d{
				x: (2*random.Float64() - 1) * scale,
				y: (2*random.Float64() - 1) * scale,
			})
		}
	})
}

// closestFaceEveryFace is closestFace measuring the distance to all the faces,
// the reference for the grid of candidates.
func closestFaceEveryFace(v vec3d) (face int, sqd float64) {
	sqd = 5.0

	for f := range NumIcosaFaces {
		if s := faceCenterPoint[f].distSq(v); s < sqd {
			face = f
			sqd = s
		}
	}

	return face, sqd
}

func TestClosestFaceMatchesEveryFace(t *testing.T) {
	t.Parallel()

	assertMatches := func(t *testing.T, give vec3d) {
		t.Helper()

		gotFace, gotSqd := give.closestFace()
		wantFace, wantSqd := closestFaceEveryFace(give)

		if gotFace != wantFace || gotSqd != wantSqd {
			t.Fatalf("closestFace(%v) = %d, %v, want %d, %v", give, gotFace, gotSqd, wantFace, wantSqd)
		}
	}

	unit := func(v vec3d) vec3d {
		v.normalize()

		return v
	}

	t.Run("random points", func(t *testing.T) {
		t.Parallel()

		random := rand.New(rand.NewSource(1))

		for range 5_000_000 {
			assertMatches(t, latLngToVec3(math.Asin(2*random.Float64()-1), (2*random.Float64()-1)*math.Pi))
		}
	})

	t.Run("a grid of latitudes and longitudes", func(t *testing.T) {
		t.Parallel()

		const perDegree = 8

		for latStep := -90 * perDegree; latStep <= 90*perDegree; latStep++ {
			for lngStep := -180 * perDegree; lngStep <= 180*perDegree; lngStep++ {
				assertMatches(t, latLngToVec3(
					float64(latStep)/perDegree*DegsToRads, float64(lngStep)/perDegree*DegsToRads))
			}
		}
	})

	t.Run("on and beside the border of every pair and triple of faces", func(t *testing.T) {
		t.Parallel()

		random := rand.New(rand.NewSource(2))

		for first, centerFirst := range faceCenterPoint {
			for second, centerSecond := range faceCenterPoint[:first] {
				// Points at the same distance from both centers: the midpoint
				// of the two, swung around their common axis.
				middle := centerFirst.linComb(1, 1, centerSecond)
				axis := centerFirst.cross(centerSecond)

				for step := -200; step <= 200; step++ {
					border := unit(middle.linComb(1, float64(step)/40, axis))
					assertMatches(t, border)

					for range 20 {
						assertMatches(t, unit(vec3d{
							x: border.x + (2*random.Float64()-1)*1e-12,
							y: border.y + (2*random.Float64()-1)*1e-12,
							z: border.z + (2*random.Float64()-1)*1e-12,
						}))
					}
				}

				for third := range second {
					corner := unit(middle.linComb(1, 1, faceCenterPoint[third]))
					assertMatches(t, corner)
					assertMatches(t, vec3d{x: -corner.x, y: -corner.y, z: -corner.z})
				}
			}
		}
	})

	t.Run("axes, box corners and values that are not numbers", func(t *testing.T) {
		t.Parallel()

		values := []float64{-1, -0.5, 0, 0.5, 1, math.Nextafter(1, 2), math.Nextafter(-1, -2), math.NaN()}

		for _, x := range values {
			for _, y := range values {
				for _, z := range values {
					give := vec3d{x: x, y: y, z: z}
					if math.Abs(give.dot(give)-1) < 1e-9 || give.dot(give) != give.dot(give) {
						assertMatches(t, give)
					}
				}
			}
		}

		for step := range faceGridSize + 1 {
			edge := float64(step)*2/faceGridSize - 1

			for _, x := range []float64{math.Nextafter(edge, -2), edge, math.Nextafter(edge, 2)} {
				if rest := 1 - x*x; rest >= 0 {
					assertMatches(t, vec3d{x: x, y: math.Sqrt(rest)})
					assertMatches(t, vec3d{y: x, z: math.Sqrt(rest)})
					assertMatches(t, vec3d{z: x, x: -math.Sqrt(rest)})
				}
			}
		}
	})
}
