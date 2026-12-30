package video

import "testing"

// FuzzSlugDate asserts the slug parsers never panic on arbitrary input and
// agree with each other: a slug in no season's shape has no date, and the
// suffixes that follow a season-1 name do not move its date.
func FuzzSlugDate(f *testing.F) {
	seeds := []string{
		"",
		"2018_0514_224801_013",
		"2018_0514_224801_013_a_opt",
		"20260329140300_000123_s0000",
		"20260329140300_000123_s0180",
		"20260329140300_000123_s0180_opt",
		"9999_9999_999999_999",
		"99999999999999_999999_s9999",
		"２０１８_0514_224801_013",
		"2018_0514_224801_01\x00",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, slug string) {
		got := Video{Slug: slug}.toDate()
		switch slugCorpus(slug) {
		case "":
			if !got.IsZero() {
				t.Fatalf("toDate(%q) = %v for a slug in no season's shape; want the zero time", slug, got)
			}
		case CorpusS1:
			if suffixed := (Video{Slug: slug + "_a_opt"}).toDate(); !suffixed.Equal(got) {
				t.Fatalf("toDate(%q) = %v, but %v with a suffix", slug, got, suffixed)
			}
		}
	})
}
