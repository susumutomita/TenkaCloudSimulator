package catalog

import (
	"database/sql"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon Polly pronunciation lexicons are stored in their own table because
// a lexicon may hold 40,000 characters, more than one shared catalog row.
// Source of the limits: https://docs.aws.amazon.com/polly/latest/dg/limits.html
// and https://docs.aws.amazon.com/general/latest/gr/pol.html.
const pollyLexiconSchema = `CREATE TABLE IF NOT EXISTS aws_polly_lexicons(
	region TEXT NOT NULL, name TEXT NOT NULL, content TEXT NOT NULL,
	alphabet TEXT NOT NULL, language TEXT NOT NULL,
	lexemes INTEGER NOT NULL, size INTEGER NOT NULL, modified_ms INTEGER NOT NULL,
	PRIMARY KEY(region, name))`

const (
	pollyMaxLexicons     = 100
	pollyMaxLexiconChars = 40000
	pollyMaxLexemeChars  = 100
	plsNamespace         = "http://www.w3.org/2005/01/pronunciation-lexicon"
)

// pollyLanguages are the language codes of the pinned botocore 1.41.6 LanguageCode
// enum plus "en": the model's documentation of LexiconAttributes.LanguageCode says
// that a lexicon with a code such as "en" applies to all English languages.
var pollyLanguages = strings.Fields("en arb cmn-CN cy-GB da-DK de-DE en-AU en-GB en-GB-WLS en-IN en-US es-ES es-MX es-US fr-CA fr-FR is-IS it-IT ja-JP hi-IN ko-KR nb-NO nl-NL pl-PL pt-BR pt-PT ro-RO ru-RU sv-SE tr-TR en-NZ en-ZA ca-ES de-AT yue-CN ar-AE fi-FI en-IE nl-BE fr-BE cs-CZ de-CH en-SG")

// plsAttributes are the derived attributes of a validated lexicon.
type plsAttributes struct {
	alphabet, language string
	lexemes, size      int
}

func plsFailure(code, format string, args ...any) error {
	return Failure(code, fmt.Sprintf(format, args...))
}

func plsAlphabetOK(alphabet string) bool { return alphabet == "ipa" || alphabet == "x-sampa" }

// parsePLS validates a W3C Pronunciation Lexicon Specification 1.0 document
// with the Amazon Polly limits and returns the attributes Polly derives.
// With legacy set it applies only the rules the previous release enforced
// (root element, alphabet, language, lexeme content and 100-character texts,
// read from the first root element only), so a lexicon that release accepted
// can always be migrated; the stricter checks apply to new PutLexicon calls.
func parsePLS(content string, legacy bool) (plsAttributes, error) {
	var out plsAttributes
	out.size = utf8.RuneCountInString(content)
	if !legacy && out.size > pollyMaxLexiconChars {
		return out, plsFailure("LexiconSizeExceededException", "A lexicon may hold at most %d characters.", pollyMaxLexiconChars)
	}
	bad := func(format string, args ...any) error { return plsFailure("InvalidLexiconException", format, args...) }
	decoder := xml.NewDecoder(strings.NewReader(content))
	var path []string // local names of the open PLS elements
	var lexeme struct{ graphemes, pronunciations int }
	rooted := false
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return out, bad("Content is not a well-formed XML document.")
		}
		switch t := token.(type) {
		case xml.StartElement:
			if len(path) == 0 {
				if rooted {
					return out, bad("Content has more than one root element.")
				}
				rooted = true
				if t.Name.Space != plsNamespace || t.Name.Local != "lexicon" {
					return out, bad("The root element must be a lexicon in the %s namespace.", plsNamespace)
				}
				attributes := map[string]string{}
				for _, a := range t.Attr {
					switch {
					case a.Name.Space == "http://www.w3.org/XML/1998/namespace" && a.Name.Local == "lang":
						attributes["xml:lang"] = a.Value
					case a.Name.Space == "" && a.Name.Local != "xmlns":
						attributes[a.Name.Local] = a.Value
					}
				}
				if !legacy && attributes["version"] != "1.0" {
					return out, bad("The lexicon element requires version=\"1.0\".")
				}
				if _, ok := attributes["xml:lang"]; !ok {
					return out, bad("The lexicon element requires xml:lang.")
				}
				if !plsAlphabetOK(attributes["alphabet"]) {
					return out, plsFailure("UnsupportedPlsAlphabetException", "The lexicon alphabet must be ipa or x-sampa.")
				}
				if !slices.Contains(pollyLanguages, attributes["xml:lang"]) {
					return out, plsFailure("UnsupportedPlsLanguageException", "The lexicon xml:lang is not an Amazon Polly language code.")
				}
				out.alphabet, out.language = attributes["alphabet"], attributes["xml:lang"]
			}
			local := ""
			if t.Name.Space == plsNamespace || legacy {
				local = t.Name.Local
			}
			if local == "lexeme" && len(path) == 1 {
				out.lexemes++
				lexeme.graphemes, lexeme.pronunciations = 0, 0
			}
			if len(path) == 2 && path[1] == "lexeme" {
				switch local {
				case "grapheme":
					lexeme.graphemes++
				case "alias", "phoneme":
					lexeme.pronunciations++
					for _, a := range t.Attr {
						if !legacy && local == "phoneme" && a.Name.Space == "" && a.Name.Local == "alphabet" && !plsAlphabetOK(a.Value) {
							return out, plsFailure("UnsupportedPlsAlphabetException", "A phoneme alphabet must be ipa or x-sampa.")
						}
					}
					var text strings.Builder
					for depth := 0; ; {
						inner, err := decoder.Token()
						if err != nil {
							return out, bad("Content is not a well-formed XML document.")
						}
						switch v := inner.(type) {
						case xml.CharData:
							text.Write(v)
						case xml.StartElement:
							if !legacy {
								return out, bad("A %s element holds text only.", local)
							}
							depth++
						case xml.EndElement:
							depth--
						}
						if depth < 0 {
							break
						}
					}
					if utf8.RuneCountInString(text.String()) > pollyMaxLexemeChars {
						return out, plsFailure("MaxLexemeLengthExceededException", "A phoneme or alias is limited to %d characters.", pollyMaxLexemeChars)
					}
					continue
				}
			}
			path = append(path, local)
		case xml.EndElement:
			if len(path) == 2 && path[1] == "lexeme" && (lexeme.graphemes == 0 || lexeme.pronunciations == 0) {
				return out, bad("Every lexeme needs at least one grapheme and one phoneme or alias.")
			}
			path = path[:len(path)-1]
			if legacy && len(path) == 0 {
				return out, nil
			}
		case xml.CharData:
			if len(path) == 0 && len(strings.TrimSpace(string(t))) > 0 {
				return out, bad("Content has text outside the root element.")
			}
		}
	}
	if !rooted {
		return out, bad("Content is not a PLS lexicon document.")
	}
	return out, nil
}

// initPolly creates the lexicon table and moves lexicons written by earlier
// versions, which kept them as shared catalog rows, into it.
func initPolly(db *sql.DB, now time.Time) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(pollyLexiconSchema); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT " + columns + " FROM aws_catalog_resources WHERE service='polly' AND kind='lexicon' ORDER BY seq")
	if err != nil {
		return err
	}
	var old []row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			rows.Close()
			return err
		}
		old = append(old, r)
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, r := range old {
		content, _ := r.Document["Content"].(string)
		attrs, err := parsePLS(content, true)
		if err != nil {
			return fmt.Errorf("polly lexicon %s in %s cannot be migrated: %w", r.Name, r.Region, err)
		}
		modified := now
		if nested, ok := r.Document["LexiconAttributes"].(map[string]any); ok {
			if text, ok := nested["LastModified"].(string); ok {
				if parsed, err := time.Parse(time.RFC3339Nano, text); err == nil {
					modified = parsed
				}
			}
		}
		if err := insertPollyLexicon(tx, r.Region, r.Name, content, attrs, modified); err != nil {
			return err
		}
		if err := deleteRow(tx, r); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func insertPollyLexicon(tx *sql.Tx, region, name, content string, attrs plsAttributes, modified time.Time) error {
	return exactlyOne(tx.Exec(`INSERT INTO aws_polly_lexicons(region,name,content,alphabet,language,lexemes,size,modified_ms)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(region,name) DO UPDATE SET content=excluded.content, alphabet=excluded.alphabet, language=excluded.language,
			lexemes=excluded.lexemes, size=excluded.size, modified_ms=excluded.modified_ms`,
		region, name, content, attrs.alphabet, attrs.language, attrs.lexemes, attrs.size, modified.UnixMilli()))
}

func (q *request) pollyARN(name string) string {
	return "arn:aws:polly:" + q.region + ":" + q.e.cfg.Account + ":lexicon/" + name
}

func pollyMissing(name string) error {
	return &fault{kind: "notfound", code: "LexiconNotFoundException", message: "Lexicon " + name + " does not exist."}
}

type pollyLexiconRow struct {
	name, content, alphabet, language string
	lexemes, size                     int
	modified                          time.Time
}

func scanPollyLexicon(scan func(...any) error) (pollyLexiconRow, error) {
	var r pollyLexiconRow
	var ms int64
	err := scan(&r.name, &r.content, &r.alphabet, &r.language, &r.lexemes, &r.size, &ms)
	r.modified = time.UnixMilli(ms).UTC()
	return r, err
}

const pollyColumns = "name,content,alphabet,language,lexemes,size,modified_ms"

func (r pollyLexiconRow) attributes(q *request) map[string]any {
	return map[string]any{"Alphabet": r.alphabet, "LanguageCode": r.language, "LastModified": r.modified.Format(time.RFC3339Nano),
		"LexiconArn": q.pollyARN(r.name), "LexemesCount": int64(r.lexemes), "Size": int64(r.size)}
}

// pollyLexicon implements PutLexicon, GetLexicon, ListLexicons and DeleteLexicon.
func pollyLexicon(q *request) (map[string]any, error) {
	name, _ := q.input["Name"].(string)
	if q.op.Name == "ListLexicons" {
		return q.listPollyLexicons()
	}
	if err := q.authorize(q.pollyARN(name)); err != nil {
		return nil, err
	}
	db := q.e.store.db
	switch q.op.Name {
	case "GetLexicon":
		r, err := scanPollyLexicon(db.QueryRowContext(q.ctx, "SELECT "+pollyColumns+" FROM aws_polly_lexicons WHERE region=? AND name=?", q.region, name).Scan)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, pollyMissing(name)
		}
		if err != nil {
			return nil, err
		}
		return q.pollyOutput(map[string]any{"Lexicon": map[string]any{"Name": r.name, "Content": r.content}, "LexiconAttributes": r.attributes(q)})
	case "DeleteLexicon":
		return map[string]any{}, q.commit(func(tx *sql.Tx) error {
			result, err := tx.ExecContext(q.ctx, "DELETE FROM aws_polly_lexicons WHERE region=? AND name=?", q.region, name)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n == 0 {
				return errors.Join(err, pollyMissing(name))
			}
			return nil
		})
	}
	content, _ := q.input["Content"].(string)
	attrs, err := parsePLS(content, false)
	if err != nil {
		return nil, err
	}
	return map[string]any{}, q.commit(func(tx *sql.Tx) error {
		var exists, total int
		if err := tx.QueryRowContext(q.ctx, "SELECT count(*), coalesce(sum(name=?),0) FROM aws_polly_lexicons WHERE region=?", name, q.region).Scan(&total, &exists); err != nil {
			return err
		}
		if exists == 0 && total >= pollyMaxLexicons {
			return &fault{kind: "limit", code: "MaxLexiconsNumberExceededException", message: fmt.Sprintf("At most %d lexicons can be stored per Region.", pollyMaxLexicons)}
		}
		return insertPollyLexicon(tx, q.region, name, content, attrs, q.now())
	})
}

// listPollyLexicons returns every lexicon of the Region in one page: the
// quota is 100 lexicons, so no continuation token is ever issued and a
// supplied token cannot be valid.
func (q *request) listPollyLexicons() (map[string]any, error) {
	if token, _ := q.input["NextToken"].(string); token != "" {
		return nil, &fault{kind: "validation", code: "InvalidNextTokenException", message: "The NextToken is invalid: ListLexicons returns a single page."}
	}
	if err := q.authorize("*"); err != nil {
		return nil, err
	}
	rows, err := q.e.store.db.QueryContext(q.ctx, "SELECT "+pollyColumns+" FROM aws_polly_lexicons WHERE region=? ORDER BY rowid", q.region)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	lexicons := []any{}
	for rows.Next() {
		r, err := scanPollyLexicon(rows.Scan)
		if err != nil {
			return nil, err
		}
		lexicons = append(lexicons, map[string]any{"Name": r.name, "Attributes": r.attributes(q)})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(lexicons, func(i, j int) bool {
		return lexicons[i].(map[string]any)["Name"].(string) < lexicons[j].(map[string]any)["Name"].(string)
	})
	return q.pollyOutput(map[string]any{"Lexicons": lexicons})
}

func (q *request) pollyOutput(value map[string]any) (map[string]any, error) {
	enc := encoder{model: q.b.model, protocol: q.b.model.Metadata.Protocol}
	raw, ok := enc.project(q.official.Output, value, 0)
	if !ok {
		return nil, errors.New("cannot encode Polly output")
	}
	return raw.(map[string]any), nil
}
