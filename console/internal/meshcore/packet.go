// Package meshcore reads just enough of a MeshCore packet to say who
// transmitted this particular RF copy of it. Layout follows Ridgeline's
// decoder (internal/meshcore), itself ported from the MIT meshcore-decoder.
package meshcore

import (
	"encoding/binary"
	"encoding/hex"
	"errors"
	"strings"
	"unicode/utf8"
)

const (
	RouteTransportFlood  = 0
	RouteFlood           = 1
	RouteDirect          = 2
	RouteTransportDirect = 3

	PayloadAdvert = 4
)

var payloadNames = []string{"REQ", "RESPONSE", "TXT", "ACK", "ADVERT", "GRP_TXT", "GRP_DATA",
	"ANON_REQ", "PATH", "TRACE", "MULTIPART", "CONTROL", "OTA", "?13", "?14", "RAW"}

// PayloadName is a short label for a payload type.
func PayloadName(t int) string {
	if t >= 0 && t < len(payloadNames) {
		return payloadNames[t]
	}
	return "?"
}

// Advert is the part of an ADVERT payload we use.
type Advert struct {
	PubKey      string // 64 upper-case hex
	Name        string
	Role        string // companion, repeater, room, sensor
	HasLocation bool
	Lat, Lon    float64
}

// Packet is a parsed header plus the transmitter of this copy.
type Packet struct {
	Route       int
	PayloadType int
	HashSize    int      // bytes per path entry (1..3)
	Path        []string // upper-case hex, one entry per hop
	Advert      *Advert

	// Transmitter identifies whoever sent THIS copy over the air, when the
	// packet says so:
	//   flood with hops -> the last hop (prefix of HashSize bytes)
	//   flood, zero hops, ADVERT -> the originator's full public key
	// Direct-routed packets name the next hop, not the sender, so they have
	// no transmitter.
	TxPrefix string // upper-case hex prefix, or full key
	TxBytes  int    // bytes of identity: 1-3 for a prefix, 32 for a full key
}

var errShort = errors.New("packet too short")

// Parse reads a raw MeshCore packet.
func Parse(b []byte) (*Packet, error) {
	if len(b) < 2 {
		return nil, errShort
	}
	p := &Packet{Route: int(b[0] & 0x03), PayloadType: int(b[0]>>2) & 0x0F}
	o := 1
	if p.Route == RouteTransportFlood || p.Route == RouteTransportDirect {
		o += 4
	}
	if len(b) < o+1 {
		return nil, errShort
	}
	p.HashSize = int(b[o]>>6) + 1
	hops := int(b[o] & 0x3F)
	if p.HashSize == 4 {
		return nil, errors.New("reserved path hash size")
	}
	o++
	if len(b) < o+hops*p.HashSize {
		return nil, errShort
	}
	for i := 0; i < hops; i++ {
		p.Path = append(p.Path, strings.ToUpper(hex.EncodeToString(b[o+i*p.HashSize:o+(i+1)*p.HashSize])))
	}
	o += hops * p.HashSize
	payload := b[o:]
	if p.PayloadType == PayloadAdvert {
		p.Advert = parseAdvert(payload)
	}

	flood := p.Route == RouteFlood || p.Route == RouteTransportFlood
	switch {
	case flood && hops > 0:
		p.TxPrefix, p.TxBytes = p.Path[hops-1], p.HashSize
	case flood && p.Advert != nil:
		p.TxPrefix, p.TxBytes = p.Advert.PubKey, 32
	}
	return p, nil
}

func parseAdvert(pl []byte) *Advert {
	const fixed = 32 + 4 + 64 + 1
	if len(pl) < fixed {
		return nil
	}
	a := &Advert{PubKey: strings.ToUpper(hex.EncodeToString(pl[:32]))}
	flags := pl[100]
	switch flags & 0x0F {
	case 2:
		a.Role = "repeater"
	case 3:
		a.Role = "room"
	case 4:
		a.Role = "sensor"
	default:
		a.Role = "companion"
	}
	o := fixed
	if flags&0x10 != 0 && len(pl) >= o+8 {
		a.HasLocation = true
		a.Lat = float64(int32(binary.LittleEndian.Uint32(pl[o:]))) / 1e6
		a.Lon = float64(int32(binary.LittleEndian.Uint32(pl[o+4:]))) / 1e6
		o += 8
		if a.Lat == 0 && a.Lon == 0 || a.Lat < -90 || a.Lat > 90 || a.Lon < -180 || a.Lon > 180 {
			a.HasLocation = false
		}
	}
	if flags&0x20 != 0 {
		o += 2
	}
	if flags&0x40 != 0 {
		o += 2
	}
	if flags&0x80 != 0 && len(pl) > o {
		a.Name = cleanName(pl[o:])
	}
	return a
}

func cleanName(b []byte) string {
	for i, c := range b {
		if c == 0 {
			b = b[:i]
			break
		}
	}
	if len(b) > 32 {
		b = b[:32]
	}
	s := strings.ToValidUTF8(string(b), "")
	var out strings.Builder
	for _, r := range s {
		if r >= 0x20 && r != 0x7F && r != utf8.RuneError {
			out.WriteRune(r)
		}
	}
	return strings.TrimSpace(out.String())
}
