package catalog

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Amazon CodeGuru Reviewer (codeguru-reviewer): existing associations of local
// CodeCommit repositories, and repository analysis code reviews that apply the
// simulator's own line rules (cgrRules) to the files at the tip of a branch.
// AWS lets nobody create an association since November 7, 2025, so
// AssociateRepository is not served and the operator supplies the existing
// ones. docs/aws-codeguru-reviewer.md lists every rule and limit.
const (
	// cgrTag marks a CodeCommit repository that CodeGuru Reviewer may read: the
	// service role policy of AWS requires the value enabled.
	cgrTag = "codeguru-reviewer"
	// cgrConfigFile is the documented suppression file at the repository root.
	cgrConfigFile = "aws-codeguru-reviewer.yml"
	cgrReviewPart = ":codereview:"
	// cgrListed is the documented period in which ListCodeReviews lists a review.
	cgrListed = 90 * 24 * time.Hour
	cgrOld    = "olderThanListed"

	// The simulator's bounds of one review; a review that exceeds one fails.
	cgrMaxFiles    = 100
	cgrMaxBytes    = 1 << 20
	cgrMaxFindings = 100
)

var codeGuruReviewer = &Service{
	Model: "codeguru-reviewer", Title: "Amazon CodeGuru Reviewer", IAMPrefix: "codeguru-reviewer", Issues: []int{165},
	Resources: []*Resource{
		{Kind: "association", Shape: "RepositoryAssociation", Summary: "RepositoryAssociationSummary", ID: "uuid",
			ARN:       "arn:{partition}:codeguru-reviewer:{region}:{account}:association:{id}",
			ARNMember: "AssociationArn", NameMember: "Name", IDMember: "AssociationId", Unique: true, IdentityOnly: true},
		// A review outlives its association, so it is no child of it; cgrReview
		// replaces the open {parent} by the association that the request names.
		{Kind: "codeReview", Shape: "CodeReview", Summary: "CodeReviewSummary", ID: "name",
			ARN:       "arn:{partition}:codeguru-reviewer:{region}:{account}:association:{parent}" + cgrReviewPart + "{name}",
			ARNMember: "CodeReviewArn", NameMember: "Name", Unique: true, IdentityOnly: true,
			Refs: map[string]string{"AssociationArn": "association"}, CheckRef: cgrReviewed,
			Aliases: map[string]string{"RepositoryAssociationArn": "AssociationArn", "RepositoryAnalysis": "SourceCodeType"},
			Generate: map[string]any{"Owner": "$account", "ProviderType": "CodeCommit", "Type": "RepositoryAnalysis",
				"AnalysisTypes": []any{"Security", "CodeQuality"}, "CreatedTimeStamp": "$now", "LastUpdatedTimeStamp": "$now"},
			At:              cgrAge,
			ProjectResponse: func(document map[string]any) { document["MetricsSummary"] = document["Metrics"] }},
		// The ARN of a recommendation is only its key in the store.
		{Kind: "recommendation", Shape: "RecommendationSummary", ID: "name", IDMember: "RecommendationId", Parent: "codeReview",
			ARN: "arn:{partition}:codeguru-reviewer:{region}:{account}:recommendation/{parent}/{id}"},
	},
	Ops: []Op{
		{Name: "DescribeRepositoryAssociation", Kind: Read, Resource: "association", Lookup: "AssociationArn"},
		{Name: "ListRepositoryAssociations", Kind: List, Resource: "association", ListRequiresWildcard: true,
			Accept: []string{"ProviderTypes", "States", "Names", "Owners"}, Keep: cgrKept},
		{Name: "DisassociateRepository", Kind: Delete, Resource: "association", Lookup: "AssociationArn",
			Record: cgrDisassociate, Set: map[string]any{"State": "Disassociating", "LastUpdatedTimeStamp": "$now"}},
		{Name: "CreateCodeReview", Kind: Create, Resource: "codeReview", From: "Type", Check: cgrRequest, AuthorizeResource: cgrAssociation, Record: cgrReview},
		{Name: "DescribeCodeReview", Kind: Read, Resource: "codeReview", Lookup: "CodeReviewArn", AuthorizeResource: cgrAssociation},
		// Every review here analyzes a repository; no pull request is reviewed.
		{Name: "ListCodeReviews", Kind: List, Resource: "codeReview", ListRequiresWildcard: true, Fixed: map[string]any{"Type": "RepositoryAnalysis"},
			Accept: []string{"ProviderTypes", "States", "RepositoryNames"}, Filters: map[string]string{"Type": "Type"}, Keep: cgrKept},
		{Name: "ListRecommendations", Kind: List, Resource: "recommendation", Parent: "CodeReviewArn", AuthorizeResource: cgrAssociation},
		{Name: "TagResource", Kind: Tag, Lookup: "resourceArn"},
		// The service authorization reference spells the action UnTagResource.
		{Name: "UntagResource", Kind: Untag, Lookup: "resourceArn", Action: "UnTagResource"},
		{Name: "ListTagsForResource", Kind: ListTags, Lookup: "resourceArn"},
	},
	Bounds: []string{
		"AWS creates no new repository associations since November 7, 2025, so AssociateRepository returns UnknownOperationException with HTTP 501. An existing association comes from the simulator operator: POST /_simulator/v1/codeguru-reviewer/associations associates a repository of the local CodeCommit and tags it codeguru-reviewer=enabled, the tag that lets the service read it. No other provider (GitHub, Bitbucket, S3Bucket) is served.",
		"CreateCodeReview reviews the files at the tip of Type.RepositoryAnalysis.RepositoryHead.BranchName with the simulator's own line rules, not with an Amazon CodeGuru detector: every rule ID begins with tenkacloud-simulator/ and every description says so. As the user guide states, only the language with more files is reviewed, .java or .py, and Java when both have the same number. Comments are ignored and the content of string literals is not reported. The review ends within the request, so Pending and Deleting never appear.",
		"A review fails, with a StateReason, when its repository is gone, lost the tag or has a customer KMS key, when the branch does not exist, when a reviewed file is not UTF-8, when aws-codeguru-reviewer.yml is at the repository root (its exclusions are not implemented), and beyond the simulator's limits of 100 files, 1 MiB and 100 recommendations. A failed review stores no recommendation. A Region holds at most 100 reviews, failed ones included; CreateCodeReview first deletes those older than 90 days, a simulator choice.",
		"SourceCodeType (an S3 build artifact, branch or commit difference, request metadata) is refused with ValidationException, and no pull request starts a review. AnalysisTypes is Security and CodeQuality unless the request names one, a simulator choice. MeteredLinesOfCodeCount counts the lines of the reviewed files that are neither blank nor only comment; SuppressedLinesOfCodeCount is 0.",
		"DisassociateRepository answers with the state Disassociating and removes the association and the repository's codeguru-reviewer tag at once. Its reviews and recommendations stay readable until they are deleted, a simulator choice. ListCodeReviews lists the reviews of the last 90 days. A list returns at most 100 items per page.",
		"Recommendation feedback (PutRecommendationFeedback, DescribeRecommendationFeedback, ListRecommendationFeedback) is not implemented and returns UnknownOperationException with HTTP 501. Tags apply to associations by ARN.",
	},
}

// relaxCodeGuruReviewARN admits the ARN of a code review. The official model
// allows one type and one identifier in Arn, which the API reference of
// DescribeCodeReview corrects to this pattern.
func relaxCodeGuruReviewARN(model *Model) {
	if shape := model.Shapes["Arn"]; shape != nil {
		shape.Pattern = strings.Replace(shape.Pattern, `:[a-z-]+:[\w-]+$`, `:([a-z-]+|[a-z-]+:[\w-]+:[a-z-]+):[\w-]+$`, 1)
	}
}

// CodeGuruAssociation names the CodeCommit repository that the operator
// declares associated, and answers with the association.
type CodeGuruAssociation struct {
	Region         string `json:"region"`
	RepositoryName string `json:"repositoryName"`
	AssociationARN string `json:"associationArn,omitempty"`
}

// SupplyCodeGuruAssociation stores an existing association of a local
// CodeCommit repository. It is the operator's stand-in for an association made
// before AWS closed them to customers, not an AWS API.
func (e *Engine) SupplyCodeGuruAssociation(ctx context.Context, in CodeGuruAssociation) (CodeGuruAssociation, error) {
	if !slices.Contains(e.cfg.Regions, in.Region) || in.AssociationARN != "" {
		return in, controlRefusal(http.StatusBadRequest, "Name a served region and a repositoryName; the simulator assigns the ARN.")
	}
	q := &request{e: e, b: &binding{spec: codeGuruReviewer}, op: &Op{Resource: "association"}, region: in.Region, ctx: ctx}
	res := q.resource()
	id, err := newID(res.ID, "")
	if err != nil {
		return in, err
	}
	now := q.now().Format(time.RFC3339Nano)
	r := row{Service: codeGuruReviewer.Model, Region: in.Region, Kind: res.Kind, ID: id, Name: in.RepositoryName, ARN: q.formatARN(res, id, in.RepositoryName, nil), Tags: map[string]string{}}
	r.Document = map[string]any{"AssociationId": id, "AssociationArn": r.ARN, "Name": r.Name, "Owner": e.cfg.Account, "ProviderType": "CodeCommit",
		"State": "Associated", "StateReason": "Supplied by the simulator operator as an existing association.", "CreatedTimeStamp": now, "LastUpdatedTimeStamp": now}
	err = q.commit(func(tx *sql.Tx) error {
		repository, err := findARN(tx, codeCommit.Model, q.cgrRepository(r.Name))
		if errors.Is(err, sql.ErrNoRows) {
			return controlRefusal(http.StatusNotFound, "CodeCommit has no repository %q in %s.", r.Name, r.Region)
		}
		if err != nil {
			return err
		}
		repository.Tags[cgrTag] = "enabled"
		if len(repository.Tags) > maxTagsPerResource {
			return controlRefusal(http.StatusConflict, "The repository has no room for the tag %s.", cgrTag)
		}
		if err := updateRow(tx, repository); err != nil {
			return err
		}
		return insertNewResource(tx, res, &r, nil)
	})
	var f *fault
	if errors.As(err, &f) {
		err = controlRefusal(http.StatusConflict, "%s", f.message)
	}
	in.AssociationARN = r.ARN
	return in, err
}

func (q *request) cgrRepository(name string) string {
	return q.formatARN(codeCommit.Resources[0], "", name, nil)
}

// cgrDisassociate withdraws the service's access to the repository.
func cgrDisassociate(q *request, tx *sql.Tx, r *row) error {
	repository, err := findARN(tx, "codecommit", q.cgrRepository(r.Name))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	delete(repository.Tags, cgrTag)
	return updateRow(tx, repository)
}

// cgrAssociation is the association that a review operation is authorized on.
func cgrAssociation(q *request, _ string) string {
	if association := dataText(q.input["RepositoryAssociationArn"]); association != "" {
		return association
	}
	association, _, _ := strings.Cut(dataText(q.input["CodeReviewArn"]), cgrReviewPart)
	return association
}

func cgrReviewed(region, _ string, document map[string]any, association row) error {
	if association.Region != region {
		return &fault{kind: "notfound", message: "The repository association does not exist in this Region."}
	}
	document["RepositoryName"] = association.Name
	return nil
}

func cgrAge(document map[string]any, now time.Time) {
	document[cgrOld] = now.Sub(gsTime(document, "CreatedTimeStamp")) > cgrListed
}

// cgrKept selects the associations or the code reviews that a list names.
func cgrKept(input, document map[string]any) bool {
	return document[cgrOld] != true && healthAny(input, "ProviderTypes", dataText(document["ProviderType"])) && healthAny(input, "States", dataText(document["State"])) &&
		healthAny(input, "Names", dataText(document["Name"])) && healthAny(input, "Owners", dataText(document["Owner"])) && healthAny(input, "RepositoryNames", dataText(document["RepositoryName"]))
}

func cgrRequest(input map[string]any) error {
	analysis, _ := lookupPath(input, "Type.RepositoryAnalysis").(map[string]any)
	if _, sent := analysis["SourceCodeType"]; sent {
		return Failure("ValidationException", "The simulator reviews only the tip of a CodeCommit branch: name it in RepositoryHead and leave out SourceCodeType.")
	}
	if dataText(lookupPath(analysis, "RepositoryHead.BranchName")) == "" {
		return Failure("ValidationException", "Type.RepositoryAnalysis.RepositoryHead.BranchName is required.")
	}
	if types, sent := lookupPath(input, "Type.AnalysisTypes").([]any); sent && len(types) == 0 {
		return Failure("ValidationException", "AnalysisTypes must name Security, CodeQuality or both.")
	}
	return nil
}

// cgrFailure is the StateReason of a review that fails.
type cgrFailure string

func (f cgrFailure) Error() string { return string(f) }

type cgrSource struct{ path, blob string }

// cgrReview reviews the branch in the transaction that stores the review.
func cgrReview(q *request, tx *sql.Tx, r *row) error {
	if err := q.cgrDropOld(tx); err != nil {
		return err
	}
	// Its recommendations are stored first, under keys that hold its name.
	if taken, err := nameTaken(tx, r.Service, r.Region, r.Kind, r.Parent, r.Name); err != nil {
		return err
	} else if taken {
		return q.resource().exists(r.Name)
	}
	r.ARN = dataText(r.Document["AssociationArn"]) + cgrReviewPart + r.Name
	r.Document["CodeReviewArn"] = r.ARN
	findings, err := q.cgrAnalyze(tx, r.Document)
	var failed cgrFailure
	if errors.As(err, &failed) {
		r.Document["State"], r.Document["StateReason"] = "Failed", string(failed)
		return nil
	}
	if err != nil {
		return err
	}
	r.Document["State"] = "Completed"
	res := q.b.spec.resource("recommendation")
	for _, finding := range findings {
		id := dataText(finding["RecommendationId"])
		found := row{Service: r.Service, Region: r.Region, Kind: res.Kind, Parent: r.ID, ID: id, Name: id, ARN: q.formatARN(res, id, id, r), Tags: map[string]string{}, Document: finding}
		if found.Seq, err = nextSeq(tx); err != nil {
			return err
		}
		if err := insertRow(tx, found); err != nil {
			return err
		}
	}
	return nil
}

// cgrDropOld deletes the reviews that ListCodeReviews no longer lists. No
// operation deletes a review, so without it a Region would stay full.
func (q *request) cgrDropOld(tx *sql.Tx) error {
	res := q.resource()
	reviews, err := list(tx, q.b.spec.Model, q.region, res.Kind, "")
	if err != nil {
		return err
	}
	for _, review := range q.current(res, reviews) {
		if review.Document[cgrOld] != true {
			continue
		}
		if err := deleteChildren(tx, review.Service, review.Region, review.ID, q.children(res)); err != nil {
			return err
		}
		if err := deleteRow(tx, review); err != nil {
			return err
		}
	}
	return nil
}

// cgrAnalyze returns the recommendations for the branch of a review and records
// in the review what was read.
func (q *request) cgrAnalyze(tx *sql.Tx, review map[string]any) ([]map[string]any, error) {
	repository, err := findARN(tx, "codecommit", q.cgrRepository(dataText(review["RepositoryName"])))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cgrFailure("The associated CodeCommit repository no longer exists.")
	}
	if err != nil {
		return nil, err
	}
	if repository.Tags[cgrTag] != "enabled" {
		return nil, cgrFailure("Source code access is revoked: the repository lacks the tag codeguru-reviewer with the value enabled.")
	}
	if gitString(repository.Document["kmsKeyId"]) != "" {
		return nil, cgrFailure("The simulator cannot read a repository that has a customer KMS key.")
	}
	g := gitStore{q.ctx, tx, repository.ARN}
	tip, err := g.tip(dataText(lookupPath(review, "SourceCodeType.RepositoryHead.BranchName")))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, cgrFailure("The branch does not exist in the repository.")
	}
	if err != nil {
		return nil, err
	}
	commit, err := g.commit(tip, "")
	if err != nil {
		return nil, err
	}
	sources := map[string][]cgrSource{}
	if err := cgrSources(g, commit.tree, "", sources); err != nil {
		return nil, err
	}
	review["ConfigFileState"] = "Absent"
	if len(sources[cgrConfigFile]) > 0 {
		review["ConfigFileState"] = "Present"
		return nil, cgrFailure("The simulator does not implement the exclusions of " + cgrConfigFile + "; remove the file to review the branch.")
	}
	// The user guide: the language with more files, and Java for a tie.
	language := ".java"
	if len(sources[".py"]) > len(sources[".java"]) {
		language = ".py"
	}
	if len(sources[language]) > cgrMaxFiles {
		return nil, cgrFailure(fmt.Sprintf("The branch holds more than %d %s files, the simulator's limit for one review.", cgrMaxFiles, language))
	}
	findings, lines, size := []map[string]any{}, 0, 0
	for _, source := range sources[language] {
		text, err := g.object("blob", source.blob)
		if err != nil {
			return nil, err
		}
		if size += len(text); size > cgrMaxBytes {
			return nil, cgrFailure(fmt.Sprintf("The %s files hold more than %d bytes, the simulator's limit for one review.", language, cgrMaxBytes))
		}
		if !utf8.Valid(text) {
			return nil, cgrFailure("A " + language + " file is not UTF-8 text.")
		}
		for i, line := range cgrCode(string(text), language) {
			if strings.TrimSpace(line) == "" {
				continue
			}
			lines++
			for _, rule := range cgrRules {
				if (rule.language == "" || rule.language == language) && slices.Contains(anyList(review["AnalysisTypes"]), any(rule.analysis)) && rule.match.MatchString(line) {
					findings = append(findings, rule.finding(source.path, i+1))
				}
			}
		}
		if len(findings) > cgrMaxFindings {
			return nil, cgrFailure(fmt.Sprintf("The rules report more than %d recommendations, the simulator's limit for one review.", cgrMaxFindings))
		}
	}
	review["Metrics"] = map[string]any{"MeteredLinesOfCodeCount": int64(lines), "SuppressedLinesOfCodeCount": int64(0), "FindingsCount": int64(len(findings))}
	return findings, nil
}

// cgrSources collects the .java and .py files below a tree by their suffix, and
// the suppression file by its name.
func cgrSources(g gitStore, tree, folder string, sources map[string][]cgrSource) error {
	entries, err := g.tree(tree)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		file := folder + entry.name
		if entry.mode == "40000" {
			if err := cgrSources(g, entry.oid, file+"/", sources); err != nil {
				return err
			}
			continue
		}
		for _, kind := range []string{".java", ".py"} {
			if strings.HasSuffix(file, kind) {
				sources[kind] = append(sources[kind], cgrSource{file, entry.oid})
			}
		}
		if file == cgrConfigFile {
			sources[file] = append(sources[file], cgrSource{file, entry.oid})
		}
	}
	return nil
}

// cgrCode returns the lines of a Java or Python file with every comment blanked
// and every character inside a string literal replaced by x, so that a rule
// matches code only and no finding depends on, or repeats, a literal.
func cgrCode(text, language string) []string {
	code, quote, comment := []byte(text), "", "#"
	if language == ".java" {
		comment = "//"
	}
	mask := func(from, to int, with byte) int {
		for ; from < min(to, len(code)); from++ {
			if code[from] != '\n' {
				code[from] = with
			}
		}
		return from
	}
	for i := 0; i < len(code); {
		rest := text[i:]
		switch {
		case quote != "" && strings.HasPrefix(rest, quote):
			i, quote = i+len(quote), ""
		case quote != "" && len(quote) == 1 && rest[0] == '\n':
			i, quote = i+1, "" // a literal of one quote ends with its line
		case quote != "" && strings.HasPrefix(rest, "\\\r\n"):
			i = mask(i, i+3, 'x')
		case quote != "" && rest[0] == '\\':
			i = mask(i, i+2, 'x')
		case quote != "":
			i = mask(i, i+1, 'x')
		case strings.HasPrefix(rest, comment):
			line, _, _ := strings.Cut(rest, "\n")
			i = mask(i, i+len(line), ' ')
		case language == ".java" && strings.HasPrefix(rest, "/*"):
			body, _, _ := strings.Cut(rest[2:], "*/")
			i = mask(i, i+len(body)+4, ' ')
		case strings.HasPrefix(rest, `"""`) || language == ".py" && strings.HasPrefix(rest, "'''"):
			i, quote = i+3, rest[:3]
		case rest[0] == '"' || rest[0] == '\'':
			i, quote = i+1, rest[:1]
		default:
			i++
		}
	}
	return strings.Split(string(code), "\n")
}

// cgrRule is one line rule of the simulator. An empty language means both.
type cgrRule struct {
	id, name, language, analysis, category, severity, advice string
	match                                                    *regexp.Regexp
}

var cgrRules = []cgrRule{
	{"hardcoded-credential", "Literal credential", "", "Security", "SecurityIssues", "High",
		"A name that contains password, passwd, secret or api key is assigned a string literal. Read the value from a secret store at run time.",
		regexp.MustCompile(`(?i)(?:password|passwd|secret|api_?key)\w*\s*=\s*["']x+["']`)},
	{"python-eval", "Call of eval or exec", ".py", "Security", "InputValidations", "High",
		"eval or exec runs its argument as code. Parse the input instead, for example with ast.literal_eval.",
		// After a word, only a keyword that precedes an expression: def eval(x) is no call.
		regexp.MustCompile(`(?:^|[^\w\s.]|\b(?:and|assert|await|del|elif|else|except|from|if|in|is|match|not|or|raise|return|while|with|yield))\s*\b(?:eval|exec)\s*\(`)},
	{"python-shell-true", "Command run by a shell", ".py", "Security", "SecurityIssues", "High",
		"shell=True passes the command to a shell. Pass a list of arguments and leave shell out.",
		regexp.MustCompile(`\bshell\s*=\s*True\b`)},
	{"python-bare-except", "except without a type", ".py", "CodeQuality", "PythonBestPractices", "Medium",
		"This except clause also catches SystemExit and KeyboardInterrupt. Name the exceptions to handle.",
		regexp.MustCompile(`^\s*except\s*:`)},
	{"python-mutable-default", "Mutable default argument", ".py", "CodeQuality", "PythonBestPractices", "Medium",
		"All calls share this default list or dictionary. Use None and create the value inside the function.",
		// The default must end its parameter, inside the parentheses of the parameter list.
		regexp.MustCompile(`^\s*(?:async\s+)?def\s+\w+\s*\((?:[^()]|\((?:[^()]|\([^()]*\))*\))*(?:[^()=!<>:]|\((?:[^()]|\([^()]*\))*\))=\s*(?:\[\s*\]|\{\s*\})\s*(?:[,)]|$)`)},
	{"java-runtime-exec", "Command run by Runtime.exec", ".java", "Security", "SecurityIssues", "High",
		"Runtime.exec starts an operating system command. Use ProcessBuilder with a fixed program and separate arguments.",
		regexp.MustCompile(`\bgetRuntime\s*\(\s*\)\s*\.\s*exec\s*\(`)},
	{"java-string-identity", "String compared by reference", ".java", "CodeQuality", "JavaBestPractices", "Medium",
		"== and != compare the references of strings, not their text. Use equals.",
		// Not == "abc".length(), which compares what the method returns.
		regexp.MustCompile(`"\s*[=!]=|[=!]=\s*"[^"]*"\s*(?:[^.\s]|$)`)},
	{"java-print-stack-trace", "printStackTrace call", ".java", "CodeQuality", "JavaBestPractices", "Low",
		"printStackTrace writes to the standard error stream. Log the exception or throw it again.",
		regexp.MustCompile(`\.\s*printStackTrace\s*\(\s*\)`)},
}

func (rule cgrRule) finding(path string, line int) map[string]any {
	id := sha256.Sum256(fmt.Appendf(nil, "%s\n%s\n%d", rule.id, path, line))
	return map[string]any{
		"RecommendationId": hex.EncodeToString(id[:]), "FilePath": path, "StartLine": int64(line), "EndLine": int64(line),
		"Description":            "Simulator rule, not an Amazon CodeGuru detector. " + rule.advice,
		"RecommendationCategory": rule.category, "Severity": rule.severity,
		"RuleMetadata": map[string]any{"RuleId": "tenkacloud-simulator/" + rule.id + "@v1.0", "RuleName": rule.name, "ShortDescription": rule.advice},
	}
}
