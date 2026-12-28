// Package imagegen lets the model make pictures, such as drawings, art,
// illustrations, diagrams and logos, with an image model on OpenRouter.
package imagegen

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/robdevops/signalbot/internal/feature"
	"github.com/robdevops/signalbot/internal/kit/img"
	"github.com/robdevops/signalbot/internal/kit/logx"
	"github.com/robdevops/signalbot/internal/kit/txt"
)

const (
	tool         = "make_image"
	defaultModel = "openai/gpt-image-2"
	label        = "**images**: drawings, art, diagrams"
)

// wantsImage matches a message that asks for a picture made, so the image
// tool is offered only then, and for the replies that follow.
var wantsImage = regexp.MustCompile(`(?i)\b(draw(s|n|ing|ings)?|drew|sketch(es|ed|ing)?|doodles?|paint(s|ed|ing|ings)?|` +
	`illustrat(e|es|ed|ing|ion|ions)|art(s|work|works|istic)?|diagrams?|images?|pictures?|pics?|photos?|photo-?realistic|` +
	`logos?|icons?|posters?|banners?|graphics?|memes?|avatars?|pfps?|stickers?|selfies?|` +
	`cartoons?|comics?|portraits?|wallpapers?|render(s|ed|ing)?|watercolou?rs?|anime|clip\s?art|infographics?|mock-?ups?|` +
	`cut-?aways?|cross-?sections?|schematics?|exploded\s+views?|blueprints?|flow\s?-?charts?|org(ani[sz]ation(al)?)?\s+charts?|gantt|mind\s?-?maps?|visuali[sz](e|es|ed|ing|ation|ations))\b`)

// ratios are the aspect ratios the model may ask for.
var ratios = []string{"1:1", "3:2", "2:3", "16:9", "9:16", "4:3", "3:4"}

const description = "Make a picture from a text prompt with an image model, and attach it to your reply: a drawing, painting, illustration, art in any style, " +
	"a diagram, a logo, an icon, a poster or a photo-like image. Use it only when the user asks for a picture to be made, " +
	"not to describe or explain one, and not for a chart of data, which the chart tools draw from the numbers. " +
	"Write the prompt in full, as the image model sees nothing else: the subject, the style, the composition, the colours and the mood, " +
	"and any text to appear in the picture, exactly. " +
	"Set kind to technical for a picture that explains or teaches: a diagram, cutaway, cross-section, schematic, infographic, " +
	"labelled or how-it-works illustration; artistic for anything else, such as art, a scene, a portrait, a logo or a meme. " +
	"For technical, first work out the facts yourself, as an expert would check them, then list each one the picture must get right in requirements: " +
	"what every label says and exactly what it points to, which way each arrow points and what it means, angles, counts, order, " +
	"what is perpendicular, parallel, above or inside what. Unless the user names a style, plan a rich infographic: a title, the main illustration, " +
	"three to six short callouts with key facts and figures, and a legend; give every word and number it should show, as the image model invents none, " +
	"and name every box, label and arrow and how they connect. " +
	"Make one picture per call, and at most 4 in a reply. It can't see or change a picture the user sent: it only makes a new one from your words. " +
	"To change a picture you made, start from its note in the conversation: keep its kind and every requirement, add the change, and rewrite the whole prompt. " +
	"After it is made, reply in one short sentence, or not at all: don't describe the picture back."

var schema = json.RawMessage(`{"type":"object","properties":{` +
	`"prompt":{"type":"string","description":"The full description of the picture for the image model."},` +
	`"aspect_ratio":{"type":"string","enum":["` + strings.Join(ratios, `","`) + `"],"description":"The picture's shape: 1:1 unless the subject suits wide (16:9, 3:2, 4:3) or tall (9:16, 2:3, 3:4)."},` +
	`"title":{"type":"string","description":"A short title for the picture, 2 to 6 words, for its file name."},` +
	`"kind":{"type":"string","enum":["technical","artistic"],"description":"technical for a diagram, cutaway, infographic or other picture that explains; artistic for anything else."},` +
	`"requirements":{"type":"array","maxItems":12,"items":{"type":"string"},"description":"For technical: each fact the picture must get exactly right, one per item."}},` +
	`"required":["prompt","kind"],"additionalProperties":false}`)

// technicalBrief opens a technical picture's prompt, and textRules close
// it: image models favour looks over accuracy unless told otherwise.
const (
	technicalBrief = "A picture that teaches, so it must be accurate: draw exactly what is described, and nothing that contradicts it. " +
		"Keep any style the description asks for, but never at the cost of accuracy; if it names none, make it a rich, polished infographic: " +
		"a bold title, a detailed main illustration with depth and texture, colour-coded sections, icons, callout boxes with the facts and figures given, " +
		"and a small legend, in a clear visual hierarchy where every part stays legible. " +
		"Draw each thing once; things too close to tell apart at the picture's scale share one mark and one label, with an inset if they must be shown apart."
	textRules = "Text: only the words given above (labels, any title or caption), spelled exactly, each short, large and legible, " +
		"a label placed next to what it names with a leader line if needed, and each label exactly once. No other text, no placeholder text, no invented numbers or values. " +
		"Every arrow points exactly as described."
)

// maxRequirements caps the requirements, and maxRequirement each one, in
// runes.
const (
	maxRequirements = 12
	maxRequirement  = 300
)

// maxPrompt caps the prompt, in runes.
const maxPrompt = 4000

// now is the clock for file names; tests set it.
var now = time.Now

// maker is what makes the pictures now: IMAGE_MODEL, "" when it turns them
// off, and IMAGE_QUALITY.
func maker(h feature.Host) (model, quality string, err error) {
	if model = h.Env("IMAGE_MODEL", defaultModel); !txt.Bool(model, true) {
		return "", "", nil
	}
	quality = strings.ToLower(h.Env("IMAGE_QUALITY", "medium"))
	return model, quality, checkQuality(quality)
}

// checkQuality is an error if v can't be IMAGE_QUALITY.
func checkQuality(v string) error {
	if v = strings.ToLower(v); !slices.Contains([]string{"", "low", "medium", "high", "auto"}, v) {
		return fmt.Errorf("IMAGE_QUALITY is %q: use low, medium, high or auto", txt.Clamp(v, 20))
	}
	return nil
}

// Register offers the image tool when the model's API can make images,
// while IMAGE_MODEL doesn't turn it off.
func Register(h feature.Host) error {
	info := h.Info()
	switch {
	case info.Model == "":
		return nil
	case info.Provider != "openrouter":
		logx.Infof("images: off, as only OpenRouter's API makes them")
		return nil
	}
	model, quality, err := maker(h)
	if err != nil {
		return err
	}
	h.OnSetting("IMAGE_QUALITY", checkQuality)
	h.OnSetting("IMAGE_MODEL", func(v string) error { // a bad quality was let be while pictures were off
		if !txt.Bool(v, true) {
			return nil
		}
		return checkQuality(h.Env("IMAGE_QUALITY", ""))
	})
	if h.OfferTools(feature.ToolGroup{
		Names:    []string{label},
		Listing:  "images (" + tool + ")",
		Keywords: wantsImage,
		Off:      func() bool { model, _, _ := maker(h); return model == "" },
		Tools:    []feature.Tool{{Name: tool, Description: description, Schema: schema, Run: run(h)}},
	}) {
		if model == "" {
			logx.Noticef("images: off (IMAGE_MODEL)")
		} else {
			logx.Noticef("images on: %s, %s quality", model, quality)
		}
	}
	return nil
}

type args struct {
	Prompt       string   `json:"prompt"`
	AspectRatio  string   `json:"aspect_ratio"`
	Title        string   `json:"title"`
	Kind         string   `json:"kind"`
	Requirements []string `json:"requirements"`
}

// imagePrompt is what the image model is asked: an artistic picture's
// prompt as the model wrote it; a technical one's inside a brief that puts
// accuracy first, with the facts it must get right listed after it.
func imagePrompt(a args) string {
	if a.Kind != "technical" {
		return a.Prompt
	}
	var b strings.Builder
	b.WriteString(technicalBrief + "\n\n" + a.Prompt + "\n\n")
	n := 0
	for _, r := range a.Requirements {
		if r = strings.TrimSpace(r); r != "" && n < maxRequirements {
			if n == 0 {
				b.WriteString("It must get these exactly right:\n")
			}
			b.WriteString("- " + txt.Clamp(r, maxRequirement) + "\n")
			n++
		}
	}
	if n > 0 {
		b.WriteString("\n")
	}
	b.WriteString(textRules)
	return b.String()
}

var errArgs = errors.New("bad arguments")

func run(h feature.Host) func(context.Context, string) (string, []feature.Picture, error) {
	return func(ctx context.Context, raw string) (string, []feature.Picture, error) {
		var a args
		if err := json.Unmarshal([]byte(raw), &a); err != nil {
			return "error: the arguments are not valid JSON", nil, errArgs
		}
		a.Prompt = strings.TrimSpace(a.Prompt)
		if a.Prompt == "" {
			return "error: prompt is empty", nil, errArgs
		}
		if !slices.Contains(ratios, a.AspectRatio) {
			a.AspectRatio = ""
		}
		a.Prompt = txt.Clamp(a.Prompt, maxPrompt)
		logx.Ctx(ctx).Infof("image asked: %s, %d requirements, %s", cmp.Or(a.Kind, "no kind"), len(a.Requirements), cmp.Or(a.AspectRatio, "model's ratio")) // never the prompt
		model, quality, err := maker(h)
		if err != nil {
			return "error: making pictures is set up wrong", nil, err
		}
		if model == "" { // turned off since the tool was offered
			return "error: making pictures is turned off", nil, errors.New("images are off")
		}
		data, err := generate(ctx, h, model, quality, a.AspectRatio, imagePrompt(a))
		if err != nil {
			return "error: the image could not be made (" + reason(err) + "). Tell the user, briefly.", nil, err
		}
		if data, err = img.Fit(data); err != nil {
			return "error: the image service returned something that can't be sent", nil, err
		}
		title := txt.Clamp(txt.SafeName(a.Title), 60)
		return "The picture is made and attached to your reply.", []feature.Picture{{Data: data, Name: fileName(title),
			HistoryNote: historyNote(a)}}, nil
	}
}

// generate asks OpenRouter's images endpoint for one PNG and returns it.
func generate(ctx context.Context, h feature.Host, model, quality, ratio, prompt string) ([]byte, error) {
	body := map[string]any{"model": model, "prompt": prompt, "n": 1, "output_format": "png", "quality": quality}
	if ratio != "" {
		body["aspect_ratio"] = ratio
	}
	data, err := h.CallAPI(ctx, "/images", body)
	if err != nil {
		return nil, err
	}
	var res struct {
		Data []struct {
			B64 string `json:"b64_json"`
		} `json:"data"`
	}
	if json.Unmarshal(data, &res) != nil || len(res.Data) == 0 || res.Data[0].B64 == "" {
		return nil, errors.New("no image in the response")
	}
	return base64.StdEncoding.DecodeString(res.Data[0].B64)
}

// historyNote is what history keeps of a picture, so a change asked for
// later can build on it: the prompt, and for a technical picture its kind
// and requirements too, which a follow-up must keep (such as "to scale").
func historyNote(a args) string {
	if a.Kind != "technical" {
		return "[sent a picture made from the prompt: " + txt.Clamp(a.Prompt, 400) + "]"
	}
	note := "[sent a technical picture made from the prompt: " + txt.Clamp(a.Prompt, 1200) + "]"
	var reqs []string
	for _, r := range a.Requirements {
		if r = strings.TrimSpace(r); r != "" && len(reqs) < maxRequirements {
			reqs = append(reqs, "- "+txt.Clamp(r, maxRequirement))
		}
	}
	if len(reqs) > 0 {
		note += "\n[its requirements:\n" + strings.Join(reqs, "\n") + "]"
	}
	return note
}

// reason is a short, safe reason a request failed, for the model: the
// API's own words only for a refusal of the prompt, which the user should
// hear about.
func reason(err error) string {
	s := strings.ToLower(err.Error())
	switch {
	case (strings.Contains(s, "status 400") || strings.Contains(s, "status 403")) &&
		(strings.Contains(s, "safety") || strings.Contains(s, "moderat") || strings.Contains(s, "policy") || strings.Contains(s, "flagged")):
		return "the image service refused the prompt under its content policy"
	case strings.Contains(s, "status 402"):
		return "the account is out of credit"
	case strings.Contains(s, "status 429"):
		return "too many requests just now"
	case errors.Is(err, context.DeadlineExceeded):
		return "it took too long"
	}
	return "the image service failed"
}

// fileName is the picture's title, or "image_" and the local time if that
// has no letter or digit.
func fileName(title string) string {
	if strings.IndexFunc(title, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) >= 0 {
		return title
	}
	return "image_" + now().Format("20060102-150405")
}
