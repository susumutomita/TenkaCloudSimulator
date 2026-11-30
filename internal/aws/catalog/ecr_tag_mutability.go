package catalog

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/susumutomita/TenkaCloudSimulator/internal/core"
	"github.com/susumutomita/TenkaCloudSimulator/internal/provider"
)

var (
	ErrECRTagMutabilityDenied           = errors.New("ECR settings require the authenticated operator and native IAM permission")
	ErrECRTagMutabilityInvalid          = errors.New("invalid ECR repository selection or tag mutability change")
	ErrECRTagMutabilityUnsupported      = errors.New("only plain ECR tag mutability without exclusions is editable")
	ErrECRTagMutabilityRevisionRequired = errors.New("select the current ECR repository settings before saving")
	ErrECRTagMutabilityStale            = errors.New("ECR repository settings changed; select them again before saving")
)

// ECRTagMutabilityTarget is one exact private repository in the Engine's
// account, partition and Region. No part of this selection grants authority.
type ECRTagMutabilityTarget struct {
	Region, RegistryID, RepositoryName, RepositoryARN string
}

// ECRTagMutabilitySnapshot exposes only the selected setting and an opaque
// revision; it is not part of any AWS SDK request or response.
type ECRTagMutabilitySnapshot struct {
	Target         ECRTagMutabilityTarget
	Mode, Revision string
}

// ECRTagMutabilityEditor is a service-owned, bounded console primitive on the
// existing native ECR store. A trusted host must retain one editor per mounted
// Engine and independently enforce the authenticated numeric-loopback and
// no-handoff transport boundary; constructing an editor mounts nothing.
type ECRTagMutabilityEditor struct {
	engine  *Engine
	binding *binding
	key     [32]byte
}

func (e *Engine) NewECRTagMutabilityEditor() (*ECRTagMutabilityEditor, error) {
	if e == nil || e.store == nil || e.cfg.AuthorizeSnapshot == nil {
		return nil, errors.New("ECR settings require native storage and one IAM policy snapshot")
	}
	for _, b := range e.bindings {
		if b.spec.Model != "ecr" {
			continue
		}
		read, write := b.ops["DescribeRepositories"], b.ops["PutImageTagMutability"]
		if read == nil || read.Kind != List || read.Resource != "repository" ||
			write == nil || write.Kind != Update || write.Resource != read.Resource {
			break
		}
		editor := &ECRTagMutabilityEditor{engine: e, binding: b}
		if _, err := rand.Read(editor.key[:]); err != nil {
			return nil, err
		}
		return editor, nil
	}
	return nil, errors.New("ECR settings require the native private repository binding")
}

// Select obtains the setting and its revision from one SQLite row read.
// Unsupported or absent rows never mint an editable revision.
func (e *ECRTagMutabilityEditor) Select(ctx context.Context, target ECRTagMutabilityTarget) (ECRTagMutabilitySnapshot, error) {
	actor, err := e.authorize(ctx, target, false)
	if err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	r, err := readECRTagMutabilityRow(ctx, e.engine.store.db, target)
	if err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	mode, err := editableECRTagMode(r)
	if err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	return ECRTagMutabilitySnapshot{Target: target, Mode: mode, Revision: e.revision(actor, r, target)}, nil
}

// Update checks and consumes the selected revision in the same SQLite
// mutation as the setting update. An accepted save advances the row revision
// even when the desired mode is already stored. There is no automatic retry.
func (e *ECRTagMutabilityEditor) Update(ctx context.Context, target ECRTagMutabilityTarget, revision, mode string) (ECRTagMutabilitySnapshot, error) {
	actor, err := e.authorize(ctx, target, true)
	if err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	if revision == "" {
		return ECRTagMutabilitySnapshot{}, ErrECRTagMutabilityRevisionRequired
	}
	if !validECRTagRevision(revision) || !plainECRTagMode(mode) {
		return ECRTagMutabilitySnapshot{}, ErrECRTagMutabilityInvalid
	}
	tx, err := e.engine.store.db.BeginTx(ctx, nil)
	if err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	defer tx.Rollback()
	r, err := readECRTagMutabilityRow(ctx, tx, target)
	if errors.Is(err, sql.ErrNoRows) {
		return ECRTagMutabilitySnapshot{}, ErrECRTagMutabilityStale
	}
	if err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	if !hmac.Equal([]byte(revision), []byte(e.revision(actor, r, target))) {
		return ECRTagMutabilitySnapshot{}, ErrECRTagMutabilityStale
	}
	if _, err := editableECRTagMode(r); err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	if r.Generation == math.MaxInt64 {
		return ECRTagMutabilitySnapshot{}, errors.New("ECR repository revision is exhausted")
	}
	r.Document["imageTagMutability"] = mode
	if err := updateRow(tx, r); err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	if err := ctx.Err(); err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	if err := tx.Commit(); err != nil {
		return ECRTagMutabilitySnapshot{}, err
	}
	r.Generation++
	return ECRTagMutabilitySnapshot{Target: target, Mode: mode, Revision: e.revision(actor, r, target)}, nil
}

func (e *ECRTagMutabilityEditor) authorize(ctx context.Context, target ECRTagMutabilityTarget, write bool) (provider.Actor, error) {
	actor, trusted := provider.ActorFromContext(ctx)
	if !trusted || actor.CredentialRole != provider.CredentialOperator ||
		actor.CredentialIdentity != core.Administrator || actor.ExerciseIdentity != core.Administrator {
		return provider.Actor{}, ErrECRTagMutabilityDenied
	}
	if e == nil || e.engine == nil || e.binding == nil {
		return provider.Actor{}, errors.New("ECR settings are not composed")
	}
	b, cfg := e.binding, e.engine.cfg
	q := request{e: e.engine, b: b, op: b.ops["DescribeRepositories"], region: target.Region}
	res := q.resource()
	if target.RegistryID != cfg.Account || !slices.Contains(cfg.Regions, target.Region) ||
		len(target.RepositoryName) > 256 || stringRules(b.model.shape("RepositoryName"), target.RepositoryName, "repositoryName") != nil ||
		target.RepositoryARN != q.formatARN(res, target.RepositoryName, target.RepositoryName, nil) {
		return provider.Actor{}, ErrECRTagMutabilityInvalid
	}
	// Use the same policy evaluator, list resource and exact mutation target
	// as the inspected native AWS operations. Do not reenter the single-
	// connection database for IAM while holding the mutation transaction.
	decide, err := cfg.AuthorizeSnapshot(ctx, actor.ExerciseIdentity)
	if err != nil {
		return provider.Actor{}, err
	}
	if decide == nil {
		return provider.Actor{}, errors.New("ECR settings received no IAM policy snapshot")
	}
	if decide(b.spec.IAMPrefix+":"+q.op.action(), q.formatARN(res, "*", "*", nil)) != "allowed" ||
		write && decide(b.spec.IAMPrefix+":"+b.ops["PutImageTagMutability"].action(), target.RepositoryARN) != "allowed" {
		return provider.Actor{}, ErrECRTagMutabilityDenied
	}
	return actor, nil
}

type ecrTagRowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readECRTagMutabilityRow(ctx context.Context, db ecrTagRowReader, target ECRTagMutabilityTarget) (row, error) {
	r, err := scanRow(db.QueryRowContext(ctx, "SELECT "+columns+
		" FROM aws_catalog_resources WHERE service='ecr' AND region=? AND kind='repository' AND parent='' AND id=? AND arn=?",
		target.Region, target.RepositoryName, target.RepositoryARN))
	if err != nil {
		return row{}, err
	}
	if r.Name != target.RepositoryName || r.Document["repositoryName"] != target.RepositoryName ||
		r.Document["repositoryArn"] != target.RepositoryARN || r.Document["registryId"] != target.RegistryID ||
		r.Seq < 1 || r.Generation < 1 {
		return row{}, errors.New("ECR repository state has inconsistent identity; preserved for repair")
	}
	return r, nil
}

func editableECRTagMode(r row) (string, error) {
	mode, ok := r.Document["imageTagMutability"].(string)
	_, exclusions := r.Document["imageTagMutabilityExclusionFilters"]
	if !ok || !plainECRTagMode(mode) || exclusions {
		return "", ErrECRTagMutabilityUnsupported
	}
	return mode, nil
}

func plainECRTagMode(mode string) bool {
	return mode == "MUTABLE" || mode == "IMMUTABLE"
}

const ecrTagRevisionPrefix = "ecr-tm-v1."

func validECRTagRevision(revision string) bool {
	body, ok := strings.CutPrefix(revision, ecrTagRevisionPrefix)
	if !ok || len(body) != base64.RawURLEncoding.EncodedLen(sha256.Size) {
		return false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(body)
	return err == nil && len(decoded) == sha256.Size
}

func (e *ECRTagMutabilityEditor) revision(actor provider.Actor, r row, target ECRTagMutabilityTarget) string {
	// The native ARN binds the partition. The independently stored sequence
	// disambiguates delete/recreate even if the name and timestamp coincide.
	mac := hmac.New(sha256.New, e.key[:])
	mac.Write([]byte(strings.Join([]string{ecrTagRevisionPrefix, string(actor.CredentialRole),
		actor.CredentialIdentity, actor.ExerciseIdentity, target.RegistryID, target.Region, r.ARN, r.ID, ""}, "\x00")))
	var version [16]byte
	binary.BigEndian.PutUint64(version[:8], uint64(r.Seq))
	binary.BigEndian.PutUint64(version[8:], uint64(r.Generation))
	mac.Write(version[:])
	return ecrTagRevisionPrefix + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}
