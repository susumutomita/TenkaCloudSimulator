package catalog

import (
	"slices"
	"strings"
)

// The voices of the pinned botocore 1.41.6 VoiceId enumeration with the
// language, gender and engines that the Amazon Polly Developer Guide lists for
// them, read on 2026-12-23. The guide's page also lists 19 newer voices that
// the pinned model does not know; they are left out.
// https://docs.aws.amazon.com/polly/latest/dg/available-voices.html
//
// Each line is: voice ID, language code, gender, engines (g generative,
// l long-form, n neural, s standard) and, for a fully bilingual voice whose
// second language the guide names, that language code.
const pollyVoiceTable = `
Aditi en-IN Female s hi-IN
Adriano it-IT Male n
Amy en-GB Female gns
Andres es-MX Male gn
Aria en-NZ Female gn
Arlet ca-ES Female n
Arthur en-GB Male n
Astrid sv-SE Female s
Ayanda en-ZA Female gn
Bianca it-IT Female gns
Brian en-GB Male gns
Burcu tr-TR Female n
Camila pt-BR Female gns
Carla it-IT Female s
Carmen ro-RO Female s
Celine fr-FR Female gs
Chantal fr-CA Female s
Conchita es-ES Female s
Cristiano pt-PT Male s
Daniel de-DE Male gn
Danielle en-US Female gln
Dora is-IS Female s
Elin sv-SE Female n
Emma en-GB Female ns
Enrique es-ES Male s
Ewa pl-PL Female gs
Filiz tr-TR Female s
Gabrielle fr-CA Female gn
Geraint en-GB-WLS Male s
Giorgio it-IT Male s
Gregory en-US Male ln
Gwyneth cy-GB Female s
Hala ar-AE Female n
Hannah de-AT Female gn
Hans de-DE Male s
Hiujin yue-CN Female n
Ida nb-NO Female n
Ines pt-PT Female ns
Isabelle fr-BE Female gn
Ivy en-US Female ns
Jacek pl-PL Male s
Jan pl-PL Male s
Jasmine en-SG Female gn
Jihye ko-KR Female n
Jitka cs-CZ Female n
Joanna en-US Female gns
Joey en-US Male ns
Justin en-US Male n
Kajal en-IN Female gn hi-IN
Karl is-IS Male s
Kazuha ja-JP Female n
Kendra en-US Female ns
Kevin en-US Male n
Kimberly en-US Female ns
Laura nl-NL Female gn
Lea fr-FR Female gns
Liam fr-CA Male gn
Lisa nl-BE Female gn
Liv nb-NO Female s
Lotte nl-NL Female s
Lucia es-ES Female gns
Lupe es-US Female gns
Mads da-DK Male s
Maja pl-PL Female s
Marlene de-DE Female s
Mathieu fr-FR Male s
Matthew en-US Male gns
Maxim ru-RU Male s
Mia es-MX Female gns
Miguel es-US Male s
Mizuki ja-JP Female s
Naja da-DK Female s
Niamh en-IE Female gn
Nicole en-AU Female s
Ola pl-PL Female gn
Olivia en-AU Female gn
Pedro es-US Male gn
Penelope es-US Female s
Raveena en-IN Female s
Remi fr-FR Male gn
Ricardo pt-BR Male s
Ruben nl-NL Male s
Russell en-AU Male gs
Ruth en-US Female gln
Sabrina de-CH Female gn
Salli en-US Female gns
Seoyeon ko-KR Female gns
Sergio es-ES Male gn
Sofie da-DK Female n
Stephen en-US Male gn
Suvi fi-FI Female gn
Takumi ja-JP Male ns
Tatyana ru-RU Female s
Thiago pt-BR Male n
Tomoko ja-JP Female n
Vicki de-DE Female gns
Vitoria pt-BR Female ns
Zayd ar-AE Male n
Zeina arb Female s
Zhiyu cmn-CN Female ns
`

// Voices whose name differs from its ASCII form, the ID.
var pollyVoiceNames = map[string]string{
	"Andres":   "Andrés",
	"Celine":   "Céline",
	"Dora":     "Dóra",
	"Ines":     "Inês",
	"Lea":      "Léa",
	"Penelope": "Penélope",
	"Remi":     "Rémi",
	"Vitoria":  "Vitória",
}

// The words of LanguageName follow the sample responses AWS publishes, not the
// table headings of the guide: "British English" is in the DescribeVoices
// example of the pinned model and "US English" in the guide's CLI exercise.
// The other words use the same form; the guide's document history has most of
// them. See docs/aws-polly.md for the ones no official text confirms.
var pollyLanguageNames = map[string]string{
	"ar-AE":     "Gulf Arabic",
	"arb":       "Arabic",
	"ca-ES":     "Catalan",
	"cmn-CN":    "Chinese Mandarin",
	"cs-CZ":     "Czech",
	"cy-GB":     "Welsh",
	"da-DK":     "Danish",
	"de-AT":     "Austrian German",
	"de-CH":     "Swiss German",
	"de-DE":     "German",
	"en-AU":     "Australian English",
	"en-GB":     "British English",
	"en-GB-WLS": "Welsh English",
	"en-IE":     "Irish English",
	"en-IN":     "Indian English",
	"en-NZ":     "New Zealand English",
	"en-SG":     "Singaporean English",
	"en-US":     "US English",
	"en-ZA":     "South African English",
	"es-ES":     "Castilian Spanish",
	"es-MX":     "Mexican Spanish",
	"es-US":     "US Spanish",
	"fi-FI":     "Finnish",
	"fr-BE":     "Belgian French",
	"fr-CA":     "Canadian French",
	"fr-FR":     "French",
	"is-IS":     "Icelandic",
	"it-IT":     "Italian",
	"ja-JP":     "Japanese",
	"ko-KR":     "Korean",
	"nb-NO":     "Norwegian",
	"nl-BE":     "Belgian Dutch",
	"nl-NL":     "Dutch",
	"pl-PL":     "Polish",
	"pt-BR":     "Brazilian Portuguese",
	"pt-PT":     "Portuguese",
	"ro-RO":     "Romanian",
	"ru-RU":     "Russian",
	"sv-SE":     "Swedish",
	"tr-TR":     "Turkish",
	"yue-CN":    "Cantonese",
}

// pollyEngines are the engines in the order DescribeVoices reports them, with
// the Regions of the simulator that offer each (nil is all): neural-voices.html,
// generative-voices.html and long-form-voices.html of the Developer Guide,
// section "Feature and region compatibility". The list of
// standard-voices.html holds all four Regions.
var pollyEngines = []struct {
	name, letter string
	regions      []string
}{
	{"generative", "g", []string{"us-east-1", "us-west-2", "ap-northeast-1"}},
	{"long-form", "l", []string{"us-east-1"}},
	{"neural", "n", nil},
	{"standard", "s", nil},
}

// pollyVoices implements DescribeVoices: the published voices of the request
// Region, ordered by ID. The list is reference data; no voice can speak here.
func pollyVoices(q *request) (map[string]any, error) {
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	if token, _ := q.input["NextToken"].(string); token != "" {
		return nil, &fault{kind: "validation", code: "InvalidNextTokenException", message: "The NextToken is invalid: DescribeVoices returns a single page."}
	}
	engine, _ := q.input["Engine"].(string)
	language, _ := q.input["LanguageCode"].(string)
	additional, _ := q.input["IncludeAdditionalLanguageCodes"].(bool)
	voices := []any{}
	for _, line := range strings.Split(strings.TrimSpace(pollyVoiceTable), "\n") {
		f := strings.Fields(line)
		id, code, gender, letters, also := f[0], f[1], f[2], f[3], f[4:]
		if language != "" && code != language && !(additional && slices.Contains(also, language)) {
			continue
		}
		engines := []any{}
		for _, e := range pollyEngines {
			if strings.Contains(letters, e.letter) && (e.regions == nil || slices.Contains(e.regions, q.region)) {
				engines = append(engines, e.name)
			}
		}
		if engine != "" && !slices.Contains(engines, any(engine)) {
			continue
		}
		name := id
		if spelled := pollyVoiceNames[id]; spelled != "" {
			name = spelled
		}
		voice := map[string]any{"Id": id, "Name": name, "Gender": gender, "LanguageCode": code,
			"LanguageName": pollyLanguageNames[code], "SupportedEngines": engines}
		if len(also) > 0 {
			codes := []any{}
			for _, c := range also {
				codes = append(codes, c)
			}
			voice["AdditionalLanguageCodes"] = codes
		}
		voices = append(voices, voice)
	}
	return q.pollyOutput(map[string]any{"Voices": voices})
}
