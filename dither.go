package main

import (
	"math"
	"math/rand"
	"sync"
)

// Colour-preview dithering for the Pebble 64-colour display (GColor8, 2 bits/channel): a blue-noise
// ordered-dither threshold mask plus an OKLab chroma boost to counter the desaturation that quantising
// to 64 colours causes. All pure-math stdlib — no cgo, no extra deps (keeps the binary static/musl-clean).

// ---- sRGB transfer ----
func srgbToLinear(v float64) float64 { // v in 0..1
	if v <= 0.04045 {
		return v / 12.92
	}
	return math.Pow((v+0.055)/1.055, 2.4)
}
func linearToSrgb(v float64) float64 {
	if v <= 0.0031308 {
		return v * 12.92
	}
	return 1.055*math.Pow(v, 1.0/2.4) - 0.055
}

// boostChromaOKLab multiplies an sRGB colour's OKLab chroma by f (>1 = more saturated), preserving hue
// and lightness — gentler on skin tones than an HSV boost, so it stays natural even at f≈1.9. f==1 is a
// no-op. Out-of-gamut results are clamped.
func boostChromaOKLab(r, g, b uint8, f float64) (uint8, uint8, uint8) {
	if f == 1.0 {
		return r, g, b
	}
	lr := srgbToLinear(float64(r) / 255)
	lg := srgbToLinear(float64(g) / 255)
	lb := srgbToLinear(float64(b) / 255)
	l := 0.4122214708*lr + 0.5363325363*lg + 0.0514459929*lb
	m := 0.2119034982*lr + 0.6806995451*lg + 0.1073969566*lb
	s := 0.0883024619*lr + 0.2817188376*lg + 0.6299787005*lb
	lc, mc, sc := math.Cbrt(l), math.Cbrt(m), math.Cbrt(s)
	bigL := 0.2104542553*lc + 0.7936177850*mc - 0.0040720468*sc
	a := (1.9779984951*lc - 2.4285922050*mc + 0.4505937099*sc) * f
	bch := (0.0259040371*lc + 0.7827717662*mc - 0.8086757660*sc) * f
	l2 := bigL + 0.3963377774*a + 0.2158037573*bch
	m2 := bigL - 0.1055613458*a - 0.0638541728*bch
	s2 := bigL - 0.0894841775*a - 1.2914855480*bch
	l2, m2, s2 = l2*l2*l2, m2*m2*m2, s2*s2*s2
	conv := func(v float64) uint8 {
		if v < 0 {
			v = 0
		} else if v > 1 {
			v = 1
		}
		return uint8(math.Round(linearToSrgb(v) * 255))
	}
	return conv(4.0767416621*l2 - 3.3077115913*m2 + 0.2309699292*s2),
		conv(-1.2684380046*l2 + 2.6097574011*m2 - 0.3413193965*s2),
		conv(-0.0041960863*l2 - 0.7034186147*m2 + 1.7076147010*s2)
}

// ---- blue-noise threshold mask (Ulichney void-and-cluster), generated once and tiled ----
const blueNoiseSize = 64

var (
	blueNoiseOnce sync.Once
	blueNoiseMask []int // blueNoiseSize² thresholds in 0..254 (matches ditheredPebbleChannel's compare)
)

// blueNoiseThreshold returns the dither threshold (0..254) for pixel (x, y), tiling the 64×64 mask.
func blueNoiseThreshold(x, y int) int {
	blueNoiseOnce.Do(genBlueNoiseMask)
	return blueNoiseMask[(y%blueNoiseSize)*blueNoiseSize+(x%blueNoiseSize)]
}

func genBlueNoiseMask() {
	const bn = blueNoiseSize
	const n = bn * bn
	bin := make([]bool, n)
	e := make([]float64, n)
	const sigma = 1.5
	const radius = 5
	type ko struct {
		dx, dy int
		w      float64
	}
	var kern []ko
	for dy := -radius; dy <= radius; dy++ {
		for dx := -radius; dx <= radius; dx++ {
			kern = append(kern, ko{dx, dy, math.Exp(-float64(dx*dx+dy*dy) / (2 * sigma * sigma))})
		}
	}
	idx := func(x, y int) int { return (((y%bn)+bn)%bn)*bn + ((x%bn)+bn)%bn }
	apply := func(lin int, sign float64) {
		x, y := lin%bn, lin/bn
		for _, k := range kern {
			e[idx(x+k.dx, y+k.dy)] += sign * k.w
		}
	}
	recompute := func() {
		for i := range e {
			e[i] = 0
		}
		for i := 0; i < n; i++ {
			if bin[i] {
				apply(i, 1)
			}
		}
	}
	tightest := func() int { // 1-pixel with max filter energy (densest cluster)
		best, bv := -1, math.Inf(-1)
		for i := 0; i < n; i++ {
			if bin[i] && e[i] > bv {
				bv, best = e[i], i
			}
		}
		return best
	}
	void := func() int { // 0-pixel with min filter energy (largest void)
		best, bv := -1, math.Inf(1)
		for i := 0; i < n; i++ {
			if !bin[i] && e[i] < bv {
				bv, best = e[i], i
			}
		}
		return best
	}
	rng := rand.New(rand.NewSource(1)) // fixed seed → deterministic mask
	ones := n / 10
	for placed := 0; placed < ones; {
		if i := rng.Intn(n); !bin[i] {
			bin[i] = true
			placed++
		}
	}
	recompute()
	for it := 0; it < 20000; it++ { // homogenise the initial pattern
		c := tightest()
		bin[c] = false
		apply(c, -1)
		v := void()
		bin[v] = true
		apply(v, 1)
		if v == c {
			break
		}
	}
	proto := make([]bool, n)
	copy(proto, bin)
	rank := make([]int, n)
	copy(bin, proto) // phase 1: rank the prototype's ones, densest cluster removed first
	recompute()
	for r := ones - 1; r >= 0; r-- {
		c := tightest()
		bin[c] = false
		apply(c, -1)
		rank[c] = r
	}
	copy(bin, proto) // phase 2/3: fill the largest voids upward
	recompute()
	for r := ones; r < n; r++ {
		v := void()
		bin[v] = true
		apply(v, 1)
		rank[v] = r
	}
	blueNoiseMask = make([]int, n)
	for i := 0; i < n; i++ {
		blueNoiseMask[i] = (rank[i] * 255) / n // uniform 0..254
	}
}
