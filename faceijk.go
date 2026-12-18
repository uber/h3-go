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
	"math"
	"math/bits"
)

type (
	vec3d    struct{ x, y, z float64 }
	vec2d    struct{ x, y float64 }
	coordIJK struct{ i, j, k int }
	faceIJK  struct {
		face  int
		coord coordIJK
	}
	baseCellRotation struct{ baseCell, ccwRot60 int }

	// faceOrientIJK describes how to transform an IJK coordinate from one
	// icosahedron face into an adjacent face's coordinate system: the adjacent
	// face, the res-0 translation, and the counterclockwise 60° rotation count.
	faceOrientIJK struct {
		face      int
		translate coordIJK
		ccwRot60  int
	}
)

// overage classifies whether an IJK coordinate has spilled past the edge of
// its icosahedron face during the reverse projection.
type overage int

// Overage classes returned by adjustOverageClassII.
const (
	noOverage overage = iota // on the original face
	faceEdge                 // on a face edge (only occurs on substrate grids)
	newFace                  // overage onto an adjacent face's interior
)

// --- Face projection ---

// faceGridSize is the number of faceGrid boxes along each axis.
const faceGridSize = 16

// faceGrid divides the cube from -1 to 1 on each axis into faceGridSize boxes
// a side. Each entry has a bit set for every icosahedron face whose center may
// be the nearest to some point of that box, so closestFace measures the
// distance to those faces alone.
var faceGrid = buildFaceGrid()

// buildFaceGrid computes faceGrid.
//
// For unit vectors the squared distances from p to face centers f and g differ
// by 2p·(g-f), which is linear in p, so over a box it is largest at a corner.
// Face f is left out of a box when some g is nearer at every corner by a
// margin far larger than the rounding of a distance or of a unit vector's
// length.
func buildFaceGrid() (grid [faceGridSize][faceGridSize][faceGridSize]uint32) {
	const (
		side   = 2.0 / faceGridSize
		margin = 1e-9
	)

	for index := range faceGridSize * faceGridSize * faceGridSize {
		indexX := index / (faceGridSize * faceGridSize)
		indexY := index / faceGridSize % faceGridSize
		indexZ := index % faceGridSize

		// The box, widened so that a coordinate rounded across an edge is
		// still inside.
		low := vec3d{x: float64(indexX)*side - 1 - margin, y: float64(indexY)*side - 1 - margin, z: float64(indexZ)*side - 1 - margin}
		high := vec3d{x: low.x + side + 2*margin, y: low.y + side + 2*margin, z: low.z + side + 2*margin}

		for face, center := range faceCenterPoint {
			nearest := true

			for _, other := range faceCenterPoint {
				// The most that p·(center-other) can be over the box.
				most := max(low.x*(center.x-other.x), high.x*(center.x-other.x)) +
					max(low.y*(center.y-other.y), high.y*(center.y-other.y)) +
					max(low.z*(center.z-other.z), high.z*(center.z-other.z))

				if most < -margin {
					nearest = false

					break
				}
			}

			if nearest {
				grid[indexX][indexY][indexZ] |= 1 << face
			}
		}
	}

	return grid
}

// faceGridIndex returns the index along one axis of the faceGrid box that
// holds coordinate, a component of a unit vector.
func faceGridIndex(coordinate float64) int {
	// A component of 1 lands one past the end. One that is not a number
	// converts to a different integer on each architecture, some of them
	// negative, so the index is held to the grid at both ends.
	return max(0, min(int((coordinate+1)*(faceGridSize/2)), faceGridSize-1))
}

// closestFace returns the icosahedron face whose center is nearest to the unit
// vector v, along with the squared chord distance to that face center. The
// nearest face is the one onto which v is gnomonically projected. Of faces at
// the same distance it is the lowest numbered.
func (v vec3d) closestFace() (face int, sqd float64) {
	sqd = 5.0

	faces := faceGrid[faceGridIndex(v.x)][faceGridIndex(v.y)][faceGridIndex(v.z)]
	for ; faces != 0; faces &= faces - 1 {
		candidate := bits.TrailingZeros32(faces)

		if s := faceCenterPoint[candidate].distSq(v); s < sqd {
			face = candidate
			sqd = s
		}
	}

	return face, sqd
}

// tangentBasis returns an orthonormal basis for the plane tangent to the unit
// sphere at point v: north points along the projection of the +Z pole onto that
// plane, and east is perpendicular to it (north × v). Together they let azimuths
// be measured in the local tangent plane at v.
func (v vec3d) tangentBasis() (north, east vec3d) {
	northPole := vec3d{0, 0, 1}
	north = northPole.linComb(1.0, -northPole.dot(v), v)
	north.normalize()
	east = north.cross(v)

	return north, east
}

// faceCenterDistSq is the squared chord distance below which a point is treated
// as sitting on its face center, where the azimuth is singular. It mirrors the
// original acos(1-sqd/2) < epsilon guard: acos(1-sqd/2) < epsilon ⟺
// sqd < 2(1-cos epsilon). For epsilon this small that exact form underflows to
// zero (cos(1e-16) rounds to 1), so use its leading-order equivalent, epsilon².
const faceCenterDistSq = epsilon * epsilon

// toHex2d gnomonically projects the unit vector v onto its closest icosahedron
// face and returns that face plus the point's 2D Hex coordinates (centered on
// the face center) at the given resolution. The radius is scaled by √7 per
// resolution and the angle is rotated for odd (Class III) resolutions. A point
// at the face center maps to the origin.
//
// The angle work uses precomputed cos/sin instead of acos/atan2/tan/sin/cos: the
// azimuth's cos/sin come straight from the tangent-plane components (so neither
// the tangent basis nor the projection need normalizing — the scale cancels in
// the ratio), the per-face and Class III rotations fold in via angle-subtraction,
// and the gnomonic tan(acos x) reduces to √(1−x²)/x.
func (v vec3d) toHex2d(res int) (face int, hex vec2d) {
	var sqd float64

	face, sqd = v.closestFace()

	// Near the face center the azimuth is singular (the tangent-plane projection
	// vanishes); the center itself maps to the origin.
	if sqd < faceCenterDistSq {
		return face, hex
	}

	// Azimuth of v from the face center, taken as cos/sin from the tangent-plane
	// components. north and the projection are left un-normalized: both the north
	// and east components scale by the same factor, which cancels in N/hyp, E/hyp.
	fc := faceCenterPoint[face]
	pole := vec3d{0, 0, 1}
	north := pole.linComb(1.0, -pole.dot(fc), fc)
	east := north.cross(fc)
	proj := v.linComb(1.0, -v.dot(fc), fc)
	nComp := proj.dot(north)
	eComp := proj.dot(east)
	hyp := math.Sqrt(nComp*nComp + eComp*eComp)
	cosAz := nComp / hyp
	sinAz := eComp / hyp

	// theta = faceAxis0 - azimuth, expanded via angle-subtraction.
	cosA := faceAxis0Cos[face]
	sinA := faceAxis0Sin[face]
	cosTheta := cosA*cosAz + sinA*sinAz
	sinTheta := sinA*cosAz - cosA*sinAz

	// Class III rotates the angle by -mAP7RotRads.
	if isResClassIII(res) {
		cosTheta, sinTheta = cosTheta*ap7RotCos+sinTheta*ap7RotSin,
			sinTheta*ap7RotCos-cosTheta*ap7RotSin
	}

	// Gnomonic scaling: r = tan(acos x) = √(1−x²)/x with x = 1 − sqd/2. The
	// √((sqd/2)(2−sqd/2)) form is (1−x)(1+x), avoiding cancellation near center.
	halfSqd := sqd * 0.5
	x := 1 - halfSqd
	r := math.Sqrt(halfSqd*(2-halfSqd)) / x
	r *= invRes0UGnomonic

	for range res {
		r *= mSqrt7
	}

	hex.x = r * cosTheta
	hex.y = r * sinTheta

	return face, hex
}

// toFaceIjk projects the unit vector v to a face and converts the resulting 2D
// Hex coordinates into face-centered IJK coordinates at the given resolution.
func (v vec3d) toFaceIjk(res int) faceIJK {
	face, hex := v.toHex2d(res)

	return faceIJK{face: face, coord: hex.toCoordIJK()}
}

// --- CoordIJK helpers ---

// normalize returns the canonical form of an IJK coordinate: the minimum
// component subtracted from all three, so that at least one component is zero
// (IJK coordinates are only defined up to a uniform offset).
func (c coordIJK) normalize() coordIJK {
	m := min(c.i, c.j, c.k)

	return coordIJK{i: c.i - m, j: c.j - m, k: c.k - m}
}

// upAp7 returns the IJK coordinate at the next coarser resolution on the Class
// II aperture-7 grid (the "up" direction), rounded to the nearest parent cell
// and normalized.
func (c coordIJK) upAp7() coordIJK {
	i := c.i - c.k
	j := c.j - c.k

	return coordIJK{
		i: int(math.Round(float64(3*i-j) * mOneSeventh)),
		j: int(math.Round(float64(i+2*j) * mOneSeventh)),
	}.normalize()
}

// upAp7r returns the IJK coordinate at the next coarser resolution on the Class
// III (rotated) aperture-7 grid, rounded to the nearest parent cell and
// normalized.
func (c coordIJK) upAp7r() coordIJK {
	i := c.i - c.k
	j := c.j - c.k

	return coordIJK{
		i: int(math.Round(float64(2*i+j) * mOneSeventh)),
		j: int(math.Round(float64(3*j-i) * mOneSeventh)),
	}.normalize()
}

// downAp7 returns the IJK coordinate at the next finer resolution on the Class
// II aperture-7 grid (the "down" direction, the exact inverse of upAp7),
// normalized.
func (c coordIJK) downAp7() coordIJK {
	return coordIJK{i: 3*c.i + c.j, j: 3*c.j + c.k, k: c.i + 3*c.k}.normalize()
}

// downAp7r returns the IJK coordinate at the next finer resolution on the Class
// III (rotated) aperture-7 grid (the inverse of upAp7r), normalized.
func (c coordIJK) downAp7r() coordIJK {
	return coordIJK{i: 3*c.i + c.k, j: c.i + 3*c.j, k: c.j + 3*c.k}.normalize()
}

// toDigit maps a unit IJK coordinate (one of the seven cells in a single
// aperture-7 neighborhood: the center plus its six neighbors) to the
// corresponding H3 digit (0–6) via a lookup table.
func (c coordIJK) toDigit() int {
	c = c.normalize()

	return unitIjkToDigitLUT[c.i][c.j][c.k]
}

// add returns the component-wise sum of two IJK coordinates.
func (c coordIJK) add(b coordIJK) coordIJK {
	return coordIJK{i: c.i + b.i, j: c.j + b.j, k: c.k + b.k}
}

// scale returns an IJK coordinate with each component multiplied by factor.
func (c coordIJK) scale(factor int) coordIJK {
	return coordIJK{i: c.i * factor, j: c.j * factor, k: c.k * factor}
}

// rotate60ccw returns the IJK coordinate rotated 60° counterclockwise about the
// origin, normalized.
func (c coordIJK) rotate60ccw() coordIJK {
	return coordIJK{i: c.i + c.k, j: c.i + c.j, k: c.j + c.k}.normalize()
}

// rotate60cw returns the IJK coordinate rotated 60° clockwise about the origin,
// normalized.
func (c coordIJK) rotate60cw() coordIJK {
	return coordIJK{i: c.i + c.j, j: c.j + c.k, k: c.i + c.k}.normalize()
}

// sub returns the component-wise difference c - b.
func (c coordIJK) sub(b coordIJK) coordIJK {
	return coordIJK{i: c.i - b.i, j: c.j - b.j, k: c.k - b.k}
}

// distance returns the grid distance between two IJK coordinates: the largest
// component of their normalized difference (normalization leaves all components
// non-negative).
func (c coordIJK) distance(b coordIJK) int {
	diff := c.sub(b).normalize()

	return max(diff.i, diff.j, diff.k)
}

// unitToDigit maps an IJK coordinate to its digit if, once normalized, it is the
// center or one of the six unit neighbors, returning numDigits otherwise.
func (c coordIJK) unitToDigit() int {
	c = c.normalize()

	// Each unsigned comparison rejects both negatives and values above one.
	if uint(c.i) > 1 || uint(c.j) > 1 || uint(c.k) > 1 {
		return numDigits
	}

	return unitIjkToDigitLUT[c.i][c.j][c.k]
}

// toCube returns the IJK coordinate as cube coordinates, suitable for linear
// interpolation along a grid line.
func (c coordIJK) toCube() coordIJK {
	i := -c.i + c.k
	j := c.j - c.k

	return coordIJK{i: i, j: j, k: -i - j}
}

// fromCube returns the normalized IJK coordinate for cube coordinates, the
// inverse of toCube.
func (c coordIJK) fromCube() coordIJK {
	return coordIJK{i: -c.i, j: c.j}.normalize()
}

// downAp3 returns the IJK coordinate at the next finer resolution on the Class
// II aperture-3 substrate grid (counterclockwise), normalized.
func (c coordIJK) downAp3() coordIJK {
	return coordIJK{i: 2*c.i + c.j, j: 2*c.j + c.k, k: c.i + 2*c.k}.normalize()
}

// downAp3r returns the IJK coordinate at the next finer resolution on the Class
// III aperture-3 substrate grid (clockwise), normalized.
func (c coordIJK) downAp3r() coordIJK {
	return coordIJK{i: 2*c.i + c.k, j: c.i + 2*c.j, k: c.j + 2*c.k}.normalize()
}

// neighbor returns the IJK coordinate of the cell one step from c in the given
// digit direction. The center and invalid digits leave the coordinate
// unchanged.
func (c coordIJK) neighbor(digit int) coordIJK {
	if digit > centerDigit && digit < numDigits {
		c = c.add(unitVecs[digit]).normalize()
	}

	return c
}

// toHex2d returns the center of the hexagon at IJK coordinate c in 2D Hex
// (Cartesian) coordinates on its face.
func (c coordIJK) toHex2d() vec2d {
	i := c.i - c.k
	j := c.j - c.k

	return vec2d{
		x: float64(i) - 0.5*float64(j),
		y: float64(j) * mSqrt3Half,
	}
}

// --- Vec2d helpers ---

// boolToInt returns 1 if condition is true and 0 otherwise. The compiler turns
// it into a flag-setting instruction, not a branch.
func boolToInt(condition bool) int {
	if condition {
		return 1
	}

	return 0
}

// toCoordIJK converts a 2D Hex coordinate (Cartesian, on a face) into the
// nearest hexagon's normalized IJK coordinate. The rounding logic selects the
// containing hex cell, and the sign-folding handles the three 120°-symmetric
// sectors when x or y is negative.
//
// Which way each comparison goes is close to a coin flip from one point to the
// next, so every choice is made by arithmetic on 0 and 1 and none by a branch.
func (v vec2d) toCoordIJK() coordIJK {
	// Fold the point into the quadrant where both coordinates are positive,
	// and skew it onto the i and j axes.
	skewJ := math.Abs(v.y) * mRSin60
	skewI := math.Abs(v.x) + skewJ/2.0

	floorI := int(skewI)
	floorJ := int(skewJ)

	fractionI := skewI - float64(floorI)
	fractionJ := skewJ - float64(floorJ)

	// The fraction lies in a unit rhombus shared by the hexagons at its four
	// corners. Which thirds of the i axis it is in decides which edges between
	// those hexagons it has to be compared with.
	firstHalf := boolToInt(fractionI < 0.5)
	firstThird := boolToInt(fractionI < 1.0/3.0)
	firstTwoThirds := boolToInt(fractionI < 2.0/3.0)

	inFirstThird := firstHalf & firstThird
	inSecondSixth := firstHalf &^ firstThird
	inThirdSixth := firstTwoThirds &^ firstHalf
	inLastThird := 1 &^ (firstHalf | firstTwoThirds)

	belowDiagonal := boolToInt(fractionJ < 1.0-fractionI)

	// Each is 1 when the hexagon is one further along that axis than the floor.
	stepI := inSecondSixth&boolToInt(1.0-fractionI <= fractionJ)&boolToInt(fractionJ < 2.0*fractionI) |
		inThirdSixth&^(boolToInt(2.0*fractionI-1.0 < fractionJ)&belowDiagonal) |
		inLastThird
	stepJ := inFirstThird&^boolToInt(fractionJ < (1.0+fractionI)/2.0) |
		(inSecondSixth|inThirdSixth)&^belowDiagonal |
		inLastThird&^boolToInt(fractionJ < fractionI/2.0)

	coordI := floorI + stepI
	coordJ := floorJ + stepJ

	// Unfold. A negative x reflects the hexagon across the j axis, which takes
	// i to j-i. A negative y then reflects it across the i axis, which takes
	// (i, j) to (i-j, -j). Each mask is all ones when its reflection applies.
	reflectX := -boolToInt(v.x < 0.0)
	reflectY := -boolToInt(v.y < 0.0)

	coordI += (coordJ - 2*coordI) & reflectX
	coordI -= coordJ & reflectY
	coordJ = (coordJ ^ reflectY) - reflectY

	return coordIJK{i: coordI, j: coordJ}.normalize()
}

// mag returns the magnitude (length) of a 2D vector.
func (v vec2d) mag() float64 {
	return math.Sqrt(v.x*v.x + v.y*v.y)
}

// intersect returns the intersection point of the line through v,p1 and the line
// through p2,p3. The lines are assumed to intersect away from their endpoints.
func (v vec2d) intersect(p1, p2, p3 vec2d) vec2d {
	s1 := vec2d{x: p1.x - v.x, y: p1.y - v.y}
	s2 := vec2d{x: p3.x - p2.x, y: p3.y - p2.y}

	t := (s2.x*(v.y-p2.y) - s2.y*(v.x-p2.x)) /
		(-s2.x*s1.y + s1.x*s2.y)

	return vec2d{x: v.x + t*s1.x, y: v.y + t*s1.y}
}

// almostEquals reports whether two 2D vectors are equal within fltEpsilon, used
// to detect when an edge intersection coincides with an existing vertex.
func (v vec2d) almostEquals(b vec2d) bool {
	return math.Abs(v.x-b.x) < fltEpsilon && math.Abs(v.y-b.y) < fltEpsilon
}

// Precomputed trig for toVec3's inverse gnomonic projection, so the hot path
// uses multiply-adds and a single sqrt instead of atan2/atan/sin/cos.
var (
	ap7RotCos = math.Cos(mAP7RotRads)
	ap7RotSin = math.Sin(mAP7RotRads)

	faceAxis0Cos, faceAxis0Sin = faceAxis0Trig()

	faceTangentNorth, faceTangentEast = faceTangentBases()
)

// faceAxis0Trig precomputes the cosine and sine of each face's axis-0 azimuth.
func faceAxis0Trig() (cos, sin [NumIcosaFaces]float64) {
	for i := range faceAxesAzRadsCII {
		cos[i] = math.Cos(faceAxesAzRadsCII[i][0])
		sin[i] = math.Sin(faceAxesAzRadsCII[i][0])
	}

	return cos, sin
}

// faceTangentBases precomputes the tangent-plane basis at each face center,
// which toVec3 needs on every call.
func faceTangentBases() (north, east [NumIcosaFaces]vec3d) {
	for i := range faceCenterPoint {
		north[i], east[i] = faceCenterPoint[i].tangentBasis()
	}

	return north, east
}

// toVec3 converts a 2D Hex coordinate on a face into a 3D unit vector. It is the
// inverse of the gnomonic projection: the radius is inverse-scaled per
// resolution (and by a further third for substrate grids), the gnomonic scaling
// is undone, and the result is placed at the computed azimuth from the face
// center. A point at the face center maps to the face center vector.
//
// The angle work is done with precomputed cos/sin rather than atan2/atan/sin/cos:
// the in-plane angle's cos/sin come straight from the vector, the per-resolution
// and per-face rotations fold in via angle-addition, and the inverse gnomonic
// uses cos(atan r)=1/√(1+r²), sin(atan r)=r/√(1+r²).
func (v vec2d) toVec3(face, res int, substrate bool) vec3d {
	mag := v.mag()
	if mag < epsilon {
		return faceCenterPoint[face]
	}

	// cos/sin of the in-plane angle theta = atan2(y, x), taken directly.
	cosTheta := v.x / mag
	sinTheta := v.y / mag

	r := mag
	for range res {
		r *= mRSqrt7
	}

	if substrate {
		r *= mOneThird
		// Substrate grids at a Class III resolution carry an extra aperture-7
		// step; H3's own vertex builders bump res to Class II before reaching
		// here, so this only matters for a hand-built odd-res substrate grid,
		// but it mirrors the C reference exactly.
		if isResClassIII(res) {
			r *= mRSqrt7
		}
	}

	r *= res0UGnomonic

	// Class III rotates the angle by mAP7RotRads before projecting (theta += rot).
	if !substrate && isResClassIII(res) {
		cosTheta, sinTheta = cosTheta*ap7RotCos-sinTheta*ap7RotSin,
			sinTheta*ap7RotCos+cosTheta*ap7RotSin
	}

	// Azimuth from the face center is faceAxis0 - theta; expand cos/sin of the
	// difference from the precomputed face-axis trig.
	cosA := faceAxis0Cos[face]
	sinA := faceAxis0Sin[face]
	cosAz := cosA*cosTheta + sinA*sinTheta
	sinAz := sinA*cosTheta - cosA*sinTheta

	// Inverse gnomonic: the projected angle is atan(r); use the half-angle
	// identities to skip atan and the following sin/cos.
	invHyp := 1.0 / math.Sqrt(1.0+r*r)
	cosR := invHyp
	sinR := r * invHyp

	dir := faceTangentNorth[face].linComb(cosAz, sinAz, faceTangentEast[face])
	out := faceCenterPoint[face].linComb(cosR, sinR, dir)
	out.normalize()

	return out
}

// --- Digit rotation ---

// rotate60ccw returns the digit reached by rotating the given H3 digit 60°
// counterclockwise about the center. The center digit is unchanged.
func rotate60ccw(digit int) int {
	switch digit {
	case kAxesDigit:
		return ikAxesDigit
	case ikAxesDigit:
		return iAxesDigit
	case iAxesDigit:
		return ijAxesDigit
	case ijAxesDigit:
		return jAxesDigit
	case jAxesDigit:
		return jkAxesDigit
	case jkAxesDigit:
		return kAxesDigit
	default:
		return digit
	}
}

// rotate60cw returns the digit reached by rotating the given H3 digit 60°
// clockwise about the center. The center digit is unchanged.
func rotate60cw(digit int) int {
	switch digit {
	case kAxesDigit:
		return jkAxesDigit
	case jkAxesDigit:
		return jAxesDigit
	case jAxesDigit:
		return ijAxesDigit
	case ijAxesDigit:
		return iAxesDigit
	case iAxesDigit:
		return ikAxesDigit
	case ikAxesDigit:
		return kAxesDigit
	default:
		return digit
	}
}

// --- H3 index rotation ---

// digitLowBits has the lowest bit of each of the fifteen resolution digits set.
const digitLowBits = h3Init / digitMask

// usedDigits returns a mask of the digits of c at its resolution and coarser,
// leaving out those of the finer resolutions it does not use.
func (c Cell) usedDigits() Cell {
	return h3Init &^ (1<<((MaxResolution-c.Resolution())*perDigitOffset) - 1)
}

// rotate60ccw returns c with every resolution digit rotated 60°
// counterclockwise, rotating the whole index about its base cell center.
func (c Cell) rotate60ccw() Cell {
	return c.rotate60ccwBy(1)
}

// rotate60cw returns c with every resolution digit rotated 60° clockwise,
// rotating the whole index about its base cell center.
func (c Cell) rotate60cw() Cell {
	const clockwise = 5

	return c.rotate60ccwBy(clockwise)
}

// rotate60ccwBy returns c rotated 60° counterclockwise rotations times about its
// base cell center, rotating every digit at once. rotations must be in [0, 6).
//
// Counterclockwise the six directions are K (001), IK (101), I (100), IJ (110),
// J (010) and JK (011): each axis is one bit, and a direction between two axes
// is both of their bits. So a half turn complements a digit, and a third of a
// turn cycles its three bits. Any number of sixths of a turn is a half turn or
// not, by its parity, and zero, one or two cycles, by its remainder modulo 3.
//
// The center digit and a digit of 7 are unchanged by a cycle, and are left out
// of the complement. The digits of resolutions finer than c's are not part of
// the cell and are put back as they were, whatever they hold.
func (c Cell) rotate60ccwBy(rotations int) Cell {
	return c.rotateDigits60ccwBy(rotations, c.usedDigits())
}

// rotateDigits60ccwBy is rotate60ccwBy for the digits in used, a mask of whole
// digits, leaving the rest of c as it is. A caller that knows every digit
// outside c's resolution is 7, which no rotation changes, can pass h3Init and
// not wait for the resolution to be read back out of c.
func (c Cell) rotateDigits60ccwBy(rotations int, used Cell) Cell {
	const cycles = 3

	digits := c & used

	if rotations%2 == 1 {
		anyBit := digits | digits>>1 | digits>>2
		allBits := digits & (digits >> 1) & (digits >> 2)
		digits ^= (anyBit &^ allBits & digitLowBits) * digitMask
	}

	switch rotations % cycles {
	case 1:
		// K to J to I to K: each bit moves up one place, the top to the bottom.
		digits = digits<<1&(digitLowBits<<1|digitLowBits<<2) | digits>>2&digitLowBits
	case 2:
		// K to I to J to K: each bit moves down one place, the bottom to the top.
		digits = digits<<2&(digitLowBits<<2) | digits>>1&(digitLowBits|digitLowBits<<1)
	}

	return c&^used | digits&used
}

// leadingNonZeroDigit returns the first (coarsest) non-center resolution digit
// of c, or the center digit if every digit is the center.
func (c Cell) leadingNonZeroDigit() int {
	digits := uint64(c & c.usedDigits()) //nolint:gosec // 45 bits
	if digits == 0 {
		return centerDigit
	}

	// The highest bit set is in the first digit that is not the center.
	place := (bits.Len64(digits) - 1) / perDigitOffset

	return int(digits >> (place * perDigitOffset) & digitMask)
}

// pentagonRotations60ccw[lead][rotations] is the number of 60° counterclockwise
// turns of the whole index that rotations pentagon rotations come to, for an
// index whose leading non-center digit is lead. Pentagons have a deleted k-axis
// subsequence, so a pentagon rotation is one turn, or two when one would leave
// the leading digit on the k axis, which keeps the index canonical.
var pentagonRotations60ccw = buildPentagonRotations()

// buildPentagonRotations computes pentagonRotations60ccw by following the
// leading digit through one pentagon rotation after another.
func buildPentagonRotations() (turns [numDigits + 1][6]int8) {
	for lead := range turns {
		digit := lead

		for rotations := 1; rotations < len(turns[lead]); rotations++ {
			digit = rotate60ccw(digit)
			turns[lead][rotations] = turns[lead][rotations-1] + 1

			if digit == kAxesDigit {
				digit = rotate60ccw(digit)
				turns[lead][rotations]++
			}
		}
	}

	return turns
}

// rotatePent60ccwBy returns c rotated 60° counterclockwise about a pentagon
// base cell center rotations times, as one turn of the whole index. rotations
// must be in [0, 6).
func (c Cell) rotatePent60ccwBy(rotations int) Cell {
	turns := int(pentagonRotations60ccw[c.leadingNonZeroDigit()][rotations])

	return c.rotate60ccwBy(turns % len(pentagonRotations60ccw[0]))
}

// rotatePent60cw rotates c 60° clockwise about a pentagon base cell center,
// going one step further when the leading digit would be left on the deleted k
// axis so the index stays canonical. Clockwise the direction before K is IK.
func (c Cell) rotatePent60cw() Cell {
	const (
		clockwise = 5
		skipping  = 4
	)

	if c.leadingNonZeroDigit() == ikAxesDigit {
		return c.rotate60ccwBy(skipping)
	}

	return c.rotate60ccwBy(clockwise)
}

// --- FaceIJK to H3 index ---

// coordAxial is an IJK coordinate reduced to two axes by subtracting k from i
// and j. Unlike a normalized coordIJK its components may be negative, and both
// aperture-7 maps are linear in it.
type coordAxial struct {
	i, j int
}

const (
	// digitStepResolutions is the number of resolution digits one digitSteps
	// entry holds.
	digitStepResolutions = 4

	// digitStepModulus is the factor by which digitStepResolutions aperture-7
	// steps scale an axial coordinate. Two consecutive steps, one of each
	// class, compose to a pure scaling by aperture, so four scale by its
	// square.
	digitStepModulus = aperture * aperture

	// aperture is the number of children of a cell.
	aperture = 7
)

// digitStep is one entry of digitSteps. Its low digitStepBits bits are the
// digits of digitStepResolutions consecutive resolutions as they sit in an
// index, the finest resolution lowest. The next two bits are the carries on
// the i and j axes: the coordinate of the ancestor digitStepResolutions
// coarser, for the residue in [0, digitStepModulus) on each axis, which is 0 or
// 1. The ancestor of any other coordinate with that residue is the carry plus
// the coordinate divided by digitStepModulus, rounded down.
type digitStep uint16

// digitStepBits is the number of bits the digits of one digitStep take.
const digitStepBits = digitStepResolutions * perDigitOffset

// digitSteps maps an axial coordinate, reduced modulo digitStepModulus on each
// axis, to its digitStep. The first index is 1 when the finest of the
// resolutions is Class III and 0 when it is Class II.
//
// Rounding to the parent commutes with shifting the coordinate by a parent
// lattice vector, so the digits of digitStepResolutions resolutions depend only
// on the position within the lattice of the ancestor that many resolutions
// coarser. That lattice is every multiple of digitStepModulus, which is what
// lets a residue stand for the coordinate.
var digitSteps = buildDigitSteps()

// buildDigitSteps computes digitSteps by walking one representative of every
// residue class up digitStepResolutions resolutions a digit at a time.
func buildDigitSteps() (steps [2][digitStepModulus * digitStepModulus]digitStep) {
	for class := range steps {
		for index := range steps[class] {
			start := coordIJK{i: index / digitStepModulus, j: index % digitStepModulus}
			ancestor := start
			digits := 0

			for i := range digitStepResolutions {
				child := ancestor

				var center coordIJK

				// The class alternates with each resolution, starting from
				// the class of the finest.
				if isResClassIII(class + i) {
					ancestor = child.upAp7()
					center = ancestor.downAp7()
				} else {
					ancestor = child.upAp7r()
					center = ancestor.downAp7r()
				}

				digits |= child.sub(center).toDigit() << (i * perDigitOffset)
			}

			carryI := ancestor.i - ancestor.k
			carryJ := ancestor.j - ancestor.k

			steps[class][index] = digitStep(digits | carryI<<digitStepBits | carryJ<<(digitStepBits+1)) //nolint:gosec // 14 bits
		}
	}

	return steps
}

// digitStepQuotient returns value divided by digitStepModulus, rounded down.
func digitStepQuotient(value int) int {
	// Division truncates toward zero, so a negative value is first moved down
	// by one less than the modulus.
	return (value - (digitStepModulus-1)&(value>>(bits.UintSize-1))) / digitStepModulus
}

// digitStep returns the digitStep of c, a coordinate at a resolution whose
// class classIII gives: 1 for Class III and 0 for Class II. It also returns c
// divided by digitStepModulus, rounded down, which the step's carries turn into
// the ancestor.
//
// The quotient does not wait for the table, so the next step's division starts
// one addition after this step's lookup.
func (c coordAxial) digitStep(classIII int) (digitStep, coordAxial) {
	quotient := coordAxial{i: digitStepQuotient(c.i), j: digitStepQuotient(c.j)}

	// What is left of each axis is in [0, digitStepModulus).
	residueI := c.i - digitStepModulus*quotient.i
	residueJ := c.j - digitStepModulus*quotient.j

	return digitSteps[classIII][digitStepModulus*residueI+residueJ], quotient
}

// digits returns the step's digits as they sit in an index, the finest
// resolution in the lowest bits.
func (s digitStep) digits() Cell {
	return Cell(s) & (1<<digitStepBits - 1)
}

// ancestor returns the coordinate digitStepResolutions coarser than the one the
// step was looked up for, given that coordinate's quotient.
func (s digitStep) ancestor(quotient coordAxial) coordAxial {
	return coordAxial{
		i: quotient.i + int(s>>digitStepBits&1),
		j: quotient.j + int(s>>(digitStepBits+1)),
	}
}

// centerDescendant returns the coordinate of the center descendant of c, a
// coordinate at res, at resolution digitStepResolutions. res must be in [1,
// digitStepResolutions).
func (c coordAxial) centerDescendant(res int) coordAxial {
	const pair = 2

	steps := digitStepResolutions - res

	// A pair of steps down, one of each class, scales by aperture.
	if steps >= pair {
		c = coordAxial{i: aperture * c.i, j: aperture * c.j}
	}

	// An odd step left over is the one into resolution digitStepResolutions,
	// which is Class II.
	if steps%pair == 1 {
		c = coordAxial{i: 3*c.i - c.j, j: c.i + 2*c.j}
	}

	return c
}

// faceAxialSide is the number of values an axial coordinate of a base cell
// takes on each axis: -maxFaceCoord to maxFaceCoord.
const faceAxialSide = 2*maxFaceCoord + 1

// axialBaseCell is one entry of faceAxialBaseCells.
type axialBaseCell struct {
	// baseCell is the base cell, or -1 where the face has none.
	baseCell int8
	// ccwRot60 is the number of 60° counterclockwise rotations into the base
	// cell's own orientation.
	ccwRot60 int8
	// pentagon is whether the base cell is a pentagon.
	pentagon bool
}

// faceAxialBaseCells is faceIjkBaseCells indexed by face and then by axial
// coordinate: (i+maxFaceCoord)*faceAxialSide + j+maxFaceCoord. Which of i, j
// and k is the smallest differs from one point to the next, so going by way of
// the normalized coordinate costs a mispredicted branch that this does not.
var faceAxialBaseCells = buildFaceAxialBaseCells()

// buildFaceAxialBaseCells computes faceAxialBaseCells.
func buildFaceAxialBaseCells() (cells [NumIcosaFaces][faceAxialSide * faceAxialSide]axialBaseCell) {
	for face := range cells {
		for index := range cells[face] {
			coord := coordIJK{
				i: index/faceAxialSide - maxFaceCoord,
				j: index%faceAxialSide - maxFaceCoord,
			}.normalize()

			if coord.i > maxFaceCoord || coord.j > maxFaceCoord || coord.k > maxFaceCoord {
				cells[face][index].baseCell = -1

				continue
			}

			rotation := faceIjkBaseCells[face][coord.i][coord.j][coord.k]
			cells[face][index] = axialBaseCell{
				baseCell: int8(rotation.baseCell), //nolint:gosec // below 122
				ccwRot60: int8(rotation.ccwRot60), //nolint:gosec // below 6
				pentagon: isBaseCellPentagon[rotation.baseCell],
			}
		}
	}

	return cells
}

// toH3 encodes a face-centered IJK coordinate at the given resolution into an H3
// cell index. It sets the mode and resolution, walks from the finest resolution
// up to the base cell digitStepResolutions digits at a time, then applies the
// base cell's canonical rotations — with the extra pentagon handling for
// pentagon base cells. It returns ErrFailed if the coordinate is out of the
// encodable range.
func (fijk faceIJK) toH3(res int) (Cell, error) {
	cell := Cell(h3Init)
	cell |= Cell(cellMode) << modeOffset
	cell |= Cell(res) << resolutionOffset

	if res == 0 {
		if fijk.coord.i > maxFaceCoord || fijk.coord.j > maxFaceCoord ||
			fijk.coord.k > maxFaceCoord {
			return 0, ErrFailed
		}

		baseCell := faceIjkBaseCells[fijk.face][fijk.coord.i][fijk.coord.j][fijk.coord.k].baseCell
		cell |= Cell(baseCell) << baseCellOffset

		return cell, nil
	}

	axial := coordAxial{i: fijk.coord.i - fijk.coord.k, j: fijk.coord.j - fijk.coord.k}
	digitRes := res

	for ; digitRes >= digitStepResolutions; digitRes -= digitStepResolutions {
		step, quotient := axial.digitStep(digitRes % 2)
		axial = step.ancestor(quotient)
		shift := (MaxResolution - digitRes) * perDigitOffset
		cell = cell&^(Cell(1<<digitStepBits-1)<<shift) | step.digits()<<shift
	}

	if digitRes > 0 {
		// Fewer digits remain than a step holds. The center descendant at
		// resolution digitStepResolutions has the same ancestors, and digits
		// of zero below digitRes, so take its step and drop those.
		step, quotient := axial.centerDescendant(digitRes).digitStep(0)
		axial = step.ancestor(quotient)
		digits := step.digits() >> ((digitStepResolutions - digitRes) * perDigitOffset)
		shift := (MaxResolution - digitRes) * perDigitOffset
		cell = cell&^(Cell(1<<(digitRes*perDigitOffset)-1)<<shift) | digits<<shift
	}

	if axial.i < -maxFaceCoord || axial.i > maxFaceCoord || axial.j < -maxFaceCoord || axial.j > maxFaceCoord {
		return 0, ErrFailed
	}

	base := faceAxialBaseCells[fijk.face][(axial.i+maxFaceCoord)*faceAxialSide+axial.j+maxFaceCoord]
	if base.baseCell < 0 {
		return 0, ErrFailed
	}

	baseCell := int(base.baseCell)
	numRots := int(base.ccwRot60)

	cell |= Cell(baseCell) << baseCellOffset

	if base.pentagon {
		const clockwise = 5

		// Every rotation here turns the whole index, so they add up to one,
		// and how far each goes depends on the leading digit alone.
		lead := cell.leadingNonZeroDigit()
		rotations := 0

		if lead == kAxesDigit {
			// The k axis is the deleted one: turn off it, toward the face
			// the coordinate came from.
			offsets := baseCellCWOffsetPent[baseCell]
			if offsets[0] == fijk.face || offsets[1] == fijk.face {
				rotations = clockwise
				lead = rotate60cw(lead)
			} else {
				rotations = 1
				lead = rotate60ccw(lead)
			}
		}

		rotations += int(pentagonRotations60ccw[lead][numRots])
		cell = cell.rotateDigits60ccwBy(rotations%len(pentagonRotations60ccw[lead]), h3Init)
	} else if numRots != 0 {
		// The digits below res are still the 7s they were set to.
		cell = cell.rotateDigits60ccwBy(numRots, h3Init)
	}

	return cell, nil
}

// --- FaceIJK to Vec3d / center point ---

// toVec3 returns the 3D unit vector at the center of the cell addressed by fijk
// at the given resolution.
func (fijk faceIJK) toVec3(res int) vec3d {
	return fijk.coord.toHex2d().toVec3(fijk.face, res, false)
}

// --- H3 index to FaceIJK ---

// toFaceIjkWithInitializedFijk walks c's resolution digits down from its base
// cell's home coordinate (passed in fijk) to the face-centered IJK coordinate of
// the cell. It returns the updated address and whether the result may have
// overflowed onto an adjacent face (possibleOverage), which the caller resolves.
func (c Cell) toFaceIjkWithInitializedFijk(fijk faceIJK) (faceIJK, bool) {
	res := c.Resolution()

	// A center base cell hierarchy with no off-center digits stays on this face.
	isCenter := fijk.coord.i == 0 && fijk.coord.j == 0 && fijk.coord.k == 0
	possibleOverage := isBaseCellPentagon[c.BaseCellNumber()] || (res != 0 && !isCenter)

	ijk := fijk.coord

	for r := 1; r <= res; r++ {
		// Down-aperture-7 into the finer grid, then step to the indexing digit's
		// neighbor. downAp7/downAp7r and neighbor each normalize; here they are
		// fused and left unnormalized until after the loop. That is exact
		// because both aperture maps send a uniform offset to a uniform offset
		// (the all-ones vector is an eigenvector of each), so normalizing once
		// at the end yields the same coordinate. Deferring it also keeps ijk in
		// registers: a pointer-receiver call inside the loop would pin it to
		// the stack. Magnitudes stay below 2^32 after 15 resolutions.
		if isResClassIII(r) { // Class III: rotate ccw
			ijk = coordIJK{i: 3*ijk.i + ijk.j, j: 3*ijk.j + ijk.k, k: ijk.i + 3*ijk.k}
		} else { // Class II: rotate cw
			ijk = coordIJK{i: 3*ijk.i + ijk.k, j: ijk.i + 3*ijk.j, k: ijk.j + 3*ijk.k}
		}

		if digit := indexDigit(c, r); digit > centerDigit && digit < numDigits {
			unit := unitVecs[digit]
			ijk = coordIJK{i: ijk.i + unit.i, j: ijk.j + unit.j, k: ijk.k + unit.k}
		}
	}

	ijk = ijk.normalize()
	fijk.coord = ijk

	return fijk, possibleOverage
}

// toFaceIjk converts an H3 cell into its FaceIJK address, resolving any overage
// onto the correct adjacent icosahedron face (with the extra handling pentagon
// base cells require). It returns ErrCellInvalid if the index's base cell is out
// of range.
func (c Cell) toFaceIjk() (faceIJK, error) {
	baseCell := c.BaseCellNumber()
	if baseCell >= NumBaseCells {
		return faceIJK{}, ErrCellInvalid
	}

	// Adjust for the pentagonal missing sequence: all of sub-sequence 5 needs to
	// be rotated (and some of sub-sequence 4 is handled during overage below).
	if isBaseCellPentagon[baseCell] && c.leadingNonZeroDigit() == ikAxesDigit {
		c = c.rotate60cw()
	}

	fijk, possibleOverage := c.toFaceIjkWithInitializedFijk(baseCellHomeFijk[baseCell])
	if !possibleOverage {
		return fijk, nil
	}

	origIJK := fijk.coord

	// If we're in Class III, drop into the next finer Class II grid to adjust.
	res := c.Resolution()
	if isResClassIII(res) {
		fijk.coord = fijk.coord.downAp7r()

		res++
	}

	// A pentagon base cell with a leading 4 digit requires special handling.
	pentLeading4 := isBaseCellPentagon[baseCell] && c.leadingNonZeroDigit() == iAxesDigit

	var ov overage

	fijk, ov = fijk.adjustOverageClassII(res, pentLeading4, false)
	if ov != noOverage {
		// A pentagon base cell can have secondary overages.
		if isBaseCellPentagon[baseCell] {
			for {
				var o overage

				fijk, o = fijk.adjustOverageClassII(res, false, false)
				if o == noOverage {
					break
				}
			}
		}

		if res != c.Resolution() {
			fijk.coord = fijk.coord.upAp7r()
		}
	} else if res != c.Resolution() {
		fijk.coord = origIJK
	}

	return fijk, nil
}

// adjustOverageClassII adjusts a FaceIJK address so it is expressed relative to
// the correct icosahedron face when the coordinate has spilled past the edge of
// its current face. pentLeading4 selects the pentagon missing-sequence fix-up,
// and substrate selects the finer substrate grid used while building cell
// boundaries. It returns the adjusted address and the overage classification.
func (fijk faceIJK) adjustOverageClassII(res int, pentLeading4, substrate bool) (faceIJK, overage) {
	ov := noOverage
	ijk := fijk.coord

	maxDim := maxDimByCIIres[res]
	if substrate {
		maxDim *= 3
	}

	sum := ijk.i + ijk.j + ijk.k

	switch {
	case substrate && sum == maxDim: // on the face edge
		ov = faceEdge
	case sum > maxDim: // overage onto an adjacent face
		ov = newFace

		var fijkOrient faceOrientIJK

		switch {
		case ijk.k > 0 && ijk.j > 0: // jk quadrant
			fijkOrient = faceNeighbors[fijk.face][dirJK]
		case ijk.k > 0: // ik quadrant
			fijkOrient = faceNeighbors[fijk.face][dirKI]

			if pentLeading4 {
				// Translate to the pentagon center, rotate to skip the missing
				// sequence, then translate back to the triangle center.
				tmp := coordIJK{i: ijk.i - maxDim, j: ijk.j, k: ijk.k}.rotate60cw()
				ijk = coordIJK{i: tmp.i + maxDim, j: tmp.j, k: tmp.k}
			}
		default: // ij quadrant
			fijkOrient = faceNeighbors[fijk.face][dirIJ]
		}

		fijk.face = fijkOrient.face

		for range fijkOrient.ccwRot60 {
			ijk = ijk.rotate60ccw()
		}

		unitScale := unitScaleByCIIres[res]
		if substrate {
			unitScale *= 3
		}

		ijk = ijk.add(fijkOrient.translate.scale(unitScale)).normalize()

		// Overage points on pentagon boundaries can end up on a face edge.
		if substrate && ijk.i+ijk.j+ijk.k == maxDim {
			ov = faceEdge
		}
	}

	fijk.coord = ijk

	return fijk, ov
}

// adjustPentVertOverage repeatedly applies the substrate overage adjustment to a
// pentagon vertex until it no longer crosses onto a new face, returning the
// final address and overage classification.
func (fijk faceIJK) adjustPentVertOverage(res int) (faceIJK, overage) {
	var ov overage

	for {
		fijk, ov = fijk.adjustOverageClassII(res, false, true)
		if ov != newFace {
			break
		}
	}

	return fijk, ov
}

// Vertices of an origin-centered cell, listed ccw from the i-axis, in the Class
// II and Class III substrate grids respectively. A pentagon's vertices are the
// first five of a hexagon's. The tables are package-level so the vertex builders
// index them in place rather than copying them on every call.
var (
	cellVertsCII = [numHexVerts]coordIJK{
		{2, 1, 0}, {1, 2, 0}, {0, 2, 1}, {0, 1, 2}, {1, 0, 2}, {2, 0, 1},
	}
	cellVertsCIII = [numHexVerts]coordIJK{
		{5, 4, 0}, {1, 5, 0}, {0, 5, 4}, {0, 1, 5}, {4, 0, 5}, {5, 0, 1},
	}
)

// toVerts returns the substrate FaceIJK addresses of a hexagon's six vertices,
// along with the (possibly incremented) substrate resolution. The cell center is
// moved into an aperture-33r substrate grid, and Class III cells get an extra
// clockwise aperture-7 step to land on a Class II substrate.
func (fijk faceIJK) toVerts(res int) (int, [numHexVerts]faceIJK) {
	verts := &cellVertsCII
	if isResClassIII(res) {
		verts = &cellVertsCIII
	}

	fijk.coord = fijk.coord.downAp3().downAp3r()

	if isResClassIII(res) {
		fijk.coord = fijk.coord.downAp7r()

		res++
	}

	var out [numHexVerts]faceIJK

	for i := range numHexVerts {
		out[i] = faceIJK{face: fijk.face, coord: fijk.coord.add(verts[i]).normalize()}
	}

	return res, out
}

// pentToVerts returns the substrate FaceIJK addresses of a pentagon's five
// vertices, along with the (possibly incremented) substrate resolution, using
// the same substrate construction as toVerts.
func (fijk faceIJK) pentToVerts(res int) (int, [numPentVerts]faceIJK) {
	verts := &cellVertsCII
	if isResClassIII(res) {
		verts = &cellVertsCIII
	}

	fijk.coord = fijk.coord.downAp3().downAp3r()

	if isResClassIII(res) {
		fijk.coord = fijk.coord.downAp7r()

		res++
	}

	var out [numPentVerts]faceIJK

	for i := range numPentVerts {
		out[i] = faceIJK{face: fijk.face, coord: fijk.coord.add(verts[i]).normalize()}
	}

	return res, out
}

// IcosahedronFaces returns the icosahedron faces (0-19) that the cell intersects,
// in no particular order. A hexagon touches one or two faces; a pentagon touches
// five.
func (c Cell) IcosahedronFaces() ([]int, error) {
	res := c.Resolution()
	isPent := c.IsPentagon()

	// Class II pentagons have every vertex on an icosahedron edge, so the
	// vertex-based check is ambiguous. Their direct child pentagons cross the
	// same faces, so use those instead. A Class II pentagon is at an even
	// resolution below the maximum, so the center child always exists.
	if isPent && !isResClassIII(res) {
		childPentagon, _ := c.CenterChild(res + 1)

		return childPentagon.IcosahedronFaces()
	}

	fijk, err := c.toFaceIjk()
	if err != nil {
		return nil, err
	}

	var (
		vertexCount int
		fijkVerts   [numHexVerts]faceIJK
		adjRes      int
	)

	if isPent {
		vertexCount = numPentVerts

		var pentVerts [numPentVerts]faceIJK

		adjRes, pentVerts = fijk.pentToVerts(res)
		copy(fijkVerts[:], pentVerts[:])
	} else {
		vertexCount = numHexVerts
		adjRes, fijkVerts = fijk.toVerts(res)
	}

	// A pentagon touches five faces, a hexagon at most two.
	faceCount := numEdgeCells
	if isPent {
		faceCount = numPentVerts
	}

	faces := make([]int, faceCount)
	for i := range faces {
		faces[i] = invalidFace
	}

	for i := range vertexCount {
		vert := fijkVerts[i]
		if isPent {
			vert, _ = vert.adjustPentVertOverage(adjRes)
		} else {
			vert, _ = vert.adjustOverageClassII(adjRes, false, true)
		}

		// Use the output array as a small hash set: find the first empty slot or
		// the slot already holding this face.
		pos := 0
		for faces[pos] != invalidFace && faces[pos] != vert.face {
			pos++

			if pos >= faceCount {
				return nil, ErrFailed
			}
		}

		faces[pos] = vert.face
	}

	out := make([]int, 0, faceCount)

	for _, face := range faces {
		if face != invalidFace {
			out = append(out, face)
		}
	}

	return out, nil
}
