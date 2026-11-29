package videogen

import (
	"strconv"
	"strings"
)

type Dimensions struct{ Width, Height int }

var ratios = []string{"16:9", "4:3", "1:1", "3:4", "9:16", "21:9"}
var ratioPairs = []Dimensions{{16, 9}, {4, 3}, {1, 1}, {3, 4}, {9, 16}, {21, 9}}
var outputSizes = map[string][]Dimensions{
	"480p":  {{854, 480}, {752, 560}, {640, 640}, {560, 752}, {480, 854}, {992, 432}},
	"720p":  {{1280, 720}, {1112, 834}, {960, 960}, {834, 1112}, {720, 1280}, {1470, 630}},
	"1080p": {{1920, 1080}, {1664, 1248}, {1440, 1440}, {1248, 1664}, {1080, 1920}, {2206, 946}},
	"4k":    {{3840, 2160}, {3326, 2494}, {2880, 2880}, {2494, 3326}, {2160, 3840}, {4398, 1886}},
}

// Ark also accepts output settings at the very end of the text part. Read
// only its documented flag/value suffix, never infer a price from prose.
func (r Request) BillingSpec() Task {
	var spec Task
	fields := strings.Fields(r.Prompt)
	for i := len(fields) - 2; i >= 0; i -= 2 {
		flag, value := fields[i], fields[i+1]
		switch flag {
		case "--rs", "--resolution":
			if _, ok := outputSizes[strings.ToLower(value)]; ok && spec.Resolution == "" {
				spec.Resolution = strings.ToLower(value)
			}
		case "--rt", "--ratio":
			if spec.Ratio == "" {
				for _, ratio := range ratios {
					if value == ratio || value == "adaptive" {
						spec.Ratio = value
						break
					}
				}
			}
		case "--dur", "--duration":
			if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && spec.Duration == 0 && (seconds == -1 || seconds >= 4 && seconds <= 30) {
				spec.Duration = seconds
			}
		case "--wm", "--watermark":
		default:
			return spec
		}
	}
	return spec
}

// YiJie's billing estimate never changes the generation payload. Only text and
// still-image input are accepted by this adapter, so input video seconds are zero.
func Estimate(task Task, first Dimensions) (string, int64) {
	res := strings.ToLower(task.Resolution)
	sizes, ok := outputSizes[res]
	if !ok {
		res = "720p"
		sizes = outputSizes[res]
	}
	size := sizes[0]
	matched := false
	for i, ratio := range ratios {
		if task.Ratio == ratio {
			size = sizes[i]
			matched = true
			break
		}
	}
	if !matched && first.Width > 0 && first.Height > 0 {
		for i, r := range ratioPairs {
			if int64(first.Width)*int64(r.Height) == int64(first.Height)*int64(r.Width) {
				size = sizes[i]
				break
			}
		}
	}
	seconds := task.Duration
	if seconds < 1 || seconds > 30 {
		seconds = 5
	}
	meter := map[string]string{"480p": "480_720", "720p": "480_720", "1080p": "1080", "4k": "4k"}[res]
	return "ark.seedance25." + meter + ".text", (seconds*int64(size.Width)*int64(size.Height)*24 + 512) / 1024
}
