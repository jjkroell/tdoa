// Package geo converts between WGS84 and a local east/north/up plane.
package geo

import "math"

const (
	a  = 6378137.0
	f  = 1 / 298.257223563
	e2 = f * (2 - f)
	// C is the speed of light in air, metres per nanosecond (vacuum / 1.0003).
	C = 0.299702547
)

// Frame is a local tangent plane around an origin.
type Frame struct {
	lat0, lon0             float64
	x0, y0, z0             float64
	sl, cl, sp, cp         float64
	mPerDegLat, mPerDegLon float64
}

func ecef(lat, lon, h float64) (x, y, z float64) {
	φ, λ := lat*math.Pi/180, lon*math.Pi/180
	n := a / math.Sqrt(1-e2*math.Sin(φ)*math.Sin(φ))
	return (n + h) * math.Cos(φ) * math.Cos(λ), (n + h) * math.Cos(φ) * math.Sin(λ), (n*(1-e2) + h) * math.Sin(φ)
}

// NewFrame centres a frame on lat, lon at height 0.
func NewFrame(lat, lon float64) *Frame {
	fr := &Frame{lat0: lat, lon0: lon}
	fr.x0, fr.y0, fr.z0 = ecef(lat, lon, 0)
	φ, λ := lat*math.Pi/180, lon*math.Pi/180
	fr.sp, fr.cp, fr.sl, fr.cl = math.Sin(φ), math.Cos(φ), math.Sin(λ), math.Cos(λ)
	// Local scale for the inverse; error is a few cm over 100 km.
	e, n, _ := fr.ENU(lat+0.01, lon, 0)
	fr.mPerDegLat = math.Hypot(e, n) / 0.01
	e, n, _ = fr.ENU(lat, lon+0.01, 0)
	fr.mPerDegLon = math.Hypot(e, n) / 0.01
	return fr
}

// ENU returns east, north, up in metres.
func (fr *Frame) ENU(lat, lon, h float64) (e, n, u float64) {
	x, y, z := ecef(lat, lon, h)
	dx, dy, dz := x-fr.x0, y-fr.y0, z-fr.z0
	e = -fr.sl*dx + fr.cl*dy
	n = -fr.sp*fr.cl*dx - fr.sp*fr.sl*dy + fr.cp*dz
	u = fr.cp*fr.cl*dx + fr.cp*fr.sl*dy + fr.sp*dz
	return
}

// LatLon inverts ENU for a point on the ground plane (good to metres within
// ~50 km, which is all the solver needs).
func (fr *Frame) LatLon(e, n float64) (lat, lon float64) {
	lat, lon = fr.lat0+n/fr.mPerDegLat, fr.lon0+e/fr.mPerDegLon
	for i := 0; i < 3; i++ { // refine against the exact forward transform
		ee, nn, _ := fr.ENU(lat, lon, 0)
		lat += (n - nn) / fr.mPerDegLat
		lon += (e - ee) / fr.mPerDegLon
	}
	return
}

// Distance is the great-circle distance in metres.
func Distance(lat1, lon1, lat2, lon2 float64) float64 {
	φ1, φ2 := lat1*math.Pi/180, lat2*math.Pi/180
	dφ, dλ := φ2-φ1, (lon2-lon1)*math.Pi/180
	h := math.Sin(dφ/2)*math.Sin(dφ/2) + math.Cos(φ1)*math.Cos(φ2)*math.Sin(dλ/2)*math.Sin(dλ/2)
	return 2 * 6371008.8 * math.Asin(math.Min(1, math.Sqrt(h)))
}
