package imagegen

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

type size struct{ width, height int }

type sizeLimits struct {
	multiple, minEdge, maxEdge, minPixels, maxPixels int
	maxRatio                                         float64
}

func (s size) dimensions(separator string) string {
	return strconv.Itoa(s.width) + separator + strconv.Itoa(s.height)
}

func (input Input) shaped() bool { return input.Aspect != "" || input.Resolution != "" }

func (input Input) ratio() float64 {
	left, right, found := strings.Cut(input.Aspect, ":")
	if !found {
		return 1
	}
	width, _ := strconv.ParseFloat(left, 64)
	height, _ := strconv.ParseFloat(right, 64)
	return width / height
}

func tier(resolution string) float64 {
	number, ok := strings.CutSuffix(strings.ToLower(resolution), "k")
	if !ok {
		return 0
	}
	value, err := strconv.ParseFloat(number, 64)
	if err != nil || math.IsInf(value, 0) || value <= 0 {
		return 0
	}
	return value
}

func (input Input) pixels() float64 {
	scale := tier(input.Resolution)
	if scale == 0 {
		scale = 1
	}
	edge := scale * 1024
	return edge * edge
}

func (input Input) fit(limits sizeLimits) size {
	ratio := input.ratio()
	if limits.maxRatio != 0 {
		ratio = min(limits.maxRatio, max(1/limits.maxRatio, ratio))
	}
	area := input.pixels()
	width, height := math.Sqrt(area*ratio), math.Sqrt(area/ratio)
	up := max(float64(limits.minEdge)/min(width, height), math.Sqrt(float64(limits.minPixels)/area))
	scaled := max(1, up)
	down := math.Inf(1)
	if limits.maxEdge != 0 {
		down = float64(limits.maxEdge) / (max(width, height) * scaled)
	}
	if limits.maxPixels != 0 {
		down = min(down, math.Sqrt(float64(limits.maxPixels)/area)/scaled)
	}
	round := math.Round
	if down <= 1 {
		round = math.Floor
	} else if up >= 1 {
		round = math.Ceil
	}
	snap := func(edge float64) int {
		n := edge * scaled * min(1, down) / float64(limits.multiple)
		return max(limits.multiple, int(round(math.Round(n*1e6)/1e6))*limits.multiple)
	}
	return size{snap(width), snap(height)}
}

func (input Input) nearest(sizes []size) size {
	ratio, pixels := math.Log(input.ratio()), math.Log(input.pixels())
	best := sizes[0]
	for _, candidate := range sizes[1:] {
		current := math.Abs(math.Log(float64(candidate.width)/float64(candidate.height)) - ratio)
		previous := math.Abs(math.Log(float64(best.width)/float64(best.height)) - ratio)
		if current < previous-1e-9 || (math.Abs(current-previous) <= 1e-9 &&
			math.Abs(math.Log(float64(candidate.width*candidate.height))-pixels) < math.Abs(math.Log(float64(best.width*best.height))-pixels)) {
			best = candidate
		}
	}
	return best
}

func (input Input) description() string {
	if input.Aspect != "" && input.Resolution != "" {
		return input.Aspect + " at " + input.Resolution
	}
	return input.Aspect + input.Resolution
}

func (input Input) exact(provider string, limits sizeLimits) (size, error) {
	fit := input.fit(limits)
	ratio, resolution := input.ratio(), tier(input.Resolution)
	missesAspect := input.Aspect != "" && math.Abs(math.Log(float64(fit.width)/float64(fit.height)/ratio)) > 0.02
	missesResolution := input.Resolution != "" && (resolution == 0 ||
		math.Abs(math.Log2(math.Sqrt(float64(fit.width*fit.height))/(resolution*1024))) > 0.5)
	if missesAspect || missesResolution {
		a, b := fit.width, fit.height
		for b != 0 {
			a, b = b, a%b
		}
		as := fmt.Sprintf("%d:%d", fit.width/a, fit.height/a)
		if fit.width/a > 32 || fit.height/a > 32 {
			as = fmt.Sprintf("%.2f:1", float64(fit.width)/float64(fit.height))
		}
		return size{}, InvalidInput(fmt.Sprintf("%s can't render %s; the closest size it takes is %s (%s). Change aspect or resolution, or set the size in native",
			provider, input.description(), fit.dimensions("x"), as))
	}
	return fit, nil
}

func openAISize(input Input, model string) string {
	model = model[strings.LastIndex(model, "/")+1:]
	var target size
	switch {
	case strings.HasPrefix(model, "dall-e-2"):
		target = input.nearest([]size{{256, 256}, {512, 512}, {1024, 1024}})
	case strings.HasPrefix(model, "dall-e-3"):
		target = input.nearest([]size{{1024, 1024}, {1792, 1024}, {1024, 1792}})
	case strings.HasPrefix(model, "gpt-image-1"), strings.HasPrefix(model, "chatgpt-image"):
		target = input.nearest([]size{{1024, 1024}, {1536, 1024}, {1024, 1536}})
	case strings.HasPrefix(model, "gpt-image-"):
		target = input.fit(sizeLimits{multiple: 16, maxEdge: 3840, minPixels: 655360, maxPixels: 8294400, maxRatio: 3})
	default:
		target = input.fit(sizeLimits{multiple: 16})
	}
	return target.dimensions("x")
}
