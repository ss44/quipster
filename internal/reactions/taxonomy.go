// Package reactions identifies probable reactions in timed subtitles and
// optionally checks candidate intervals against a local or hosted model.
package reactions

import (
	"regexp"
	"strings"
	"unicode"

	"quipster/internal/store"
)

// A direction can describe an action directly or merely suggest a feeling.
// Keep those cases distinct, even if the same caption supports both.
type category struct {
	name, synonyms, clues, phrases string
}

var categories = []category{
	{"clapping", "clap|applause|applauding|applauds|claps|slow clap|slow clapping", "", ""},
	{"dumbfounded", "stunned|speechless|flabbergasted|dumbstruck|stunned silence", "gasps|gasping", "you did what|i don't even know what to say|i have no words|you can't be serious"},
	{"bewildered", "confused|puzzled|confusion|bewilderment|perplexed|baffled", "", "what is going on|what's going on|am i missing something|i don't understand|what just happened"},
	{"offended", "insulted|indignant|outraged", "scoffs", "how dare you|excuse me|you take that back|take that back|what did you just call me"},
	{"shocked", "surprised|astonished|startled|surprise|shock", "gasps|gasping|stunned silence", "you did what|oh my god|i can't believe it|no way"},
	{"incredulous", "disbelief|in disbelief", "scoffs", "are you kidding me|you can't be serious|you've got to be kidding|you did what"},
	{"annoyed", "irritated|exasperated|annoyance|frustrated", "sighs|sighing|groans|scoffs|rolls eyes", "give me a break|will you stop|for crying out loud|not again"},
	{"amused", "amusement", "laughs|laughter|chuckles|snickers|giggling|laughing", "that's hilarious|that's so funny"},
	{"awkward", "awkward silence|uncomfortable|awkwardly", "nervous laughter|laughs nervously", "well this is awkward|this is awkward"},
	{"sarcastic", "sarcasm|sarcastically", "rolls eyes", "oh fantastic|well isn't that just great|yeah right"},
	{"disappointed", "disappointment|dejected", "sighs", "i expected more from you|you let me down|what a shame"},
	{"impressed", "admiringly|in awe|amazed", "", "that was actually pretty good|i'm impressed|that's incredible"},
	{"disgusted", "disgust|repulsed|grossed out", "gags|retches|gagging", "that's disgusting|that's gross"},
	{"eye roll", "rolls eyes|rolling eyes|rolls his eyes|rolls her eyes|rolls their eyes|eye rolling", "", ""},
	{"staring", "stares|blank stare|stares blankly|deadpan", "", ""},
	{"laughing", "laughs|laughter|chuckles|chuckling|snickers|giggles|giggling|laugh", "", ""},
	{"crying", "cries|sobs|sobbing|weeping|weeps", "", ""},
	{"cheering", "cheers|whooping|whoops", "", ""},
	{"gasping", "gasps|gasp", "", ""},
	{"sighing", "sighs|sigh", "", ""},
	{"screaming", "screams|shrieks|shrieking", "", ""},
	{"angry", "furious|anger|enraged", "yells|shouts", "get out of here|i've had enough"},
	{"scared", "terrified|frightened|afraid", "whimpers|screams", "i'm scared|don't hurt me"},
	{"smiling", "smiles|grins|grinning|smirks|smirking", "", ""},
}

func normalize(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(strings.ReplaceAll(s, "’", "'")), func(r rune) bool { return !unicode.IsLetter(r) && r != '\'' }), " ")
}

var aliases = func() map[string]string {
	a := map[string]string{}
	for _, c := range categories {
		for _, word := range strings.Split(c.name+"|"+c.synonyms, "|") {
			a[word] = c.name
		}
	}
	return a
}()

// Lookup resolves a whole query to a tag and an example-rich semantic query.
func Lookup(q string) (tag, prompt string) {
	name := aliases[normalize(q)]
	for _, c := range categories {
		if c.name == name {
			return name, strings.TrimSpace(name + " reaction " + strings.ReplaceAll(c.phrases, "|", " / "))
		}
	}
	return "", q
}

var direction = regexp.MustCompile(`\[[^\]\n]{1,160}\]|\([^()\n]{1,160}\)`)

type rule struct {
	name                   string
	direct, clues, phrases []string
}

// Pad once to match whole words without compiling expressions or splitting
// dictionaries for each of the millions of cues in an existing library.
func patterns(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, "|")
	for i, p := range parts {
		parts[i] = " " + p + " "
	}
	return parts
}

var rules = func() []rule {
	result := make([]rule, len(categories))
	for i, c := range categories {
		result[i] = rule{c.name, patterns(c.name + "|" + c.synonyms), patterns(c.clues), patterns(c.phrases)}
	}
	return result
}()

func contains(words string, alternatives []string) bool {
	for _, phrase := range alternatives {
		if strings.Contains(words, phrase) {
			return true
		}
	}
	return false
}

func classify(cue store.Cue) []store.Reaction {
	text := cue.Text
	var dirs strings.Builder
	speech := direction.ReplaceAllStringFunc(text, func(d string) string {
		dirs.WriteString(" " + normalize(d) + " ")
		return " "
	})
	words := " " + normalize(speech) + " "
	var hits []store.Reaction //nolint:prealloc // Most lines have no reaction.
	for _, c := range rules {
		source := ""
		switch {
		case dirs.Len() > 0 && contains(dirs.String(), c.direct):
			source = "caption"
		case dirs.Len() > 0 && contains(dirs.String(), c.clues):
			source = "inferred"
		case contains(words, c.phrases):
			source = "inferred"
		default:
			continue
		}
		hits = append(hits, store.Reaction{Idx: cue.Idx, Tag: c.name, Source: source})
	}
	return hits
}

// Bounds includes the lead-in before a reply, where the expression may
// precede the dialog. A gap by itself never creates a reaction.
func Bounds(start, end, duration float64) (float64, float64) {
	lo := max(0, start-2.5)
	hi := min(end+0.75, start+7)
	if duration > 0 {
		hi = min(duration, hi)
	}
	return lo, hi
}
