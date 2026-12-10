package catalog

import (
	"fmt"
	"regexp"
	"strings"
)

// Amazon EMR input rules. Every member the simulator cannot honour is refused
// instead of being accepted and ignored.

const (
	emrReleaseLabel     = "emr-6.15.0"
	emrInstanceType     = "m5.xlarge"
	emrStepsPerRequest  = 16
	emrMaxTags          = 8
	emrMaxCancelIDs     = 16
	emrMaxTerminateIDs  = 10
	emrDistCpCommand    = "command-runner.jar"
	emrDistCpSubcommand = "s3-dist-cp"
)

var (
	emrClusterID = regexp.MustCompile(`^j-[A-Z0-9]{13}$`)
	emrStepID    = regexp.MustCompile(`^s-[A-Z0-9]{13}$`)
	emrBucket    = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
	emrTagKey    = regexp.MustCompile(`^(?:[^\x00-\x1f\x7f]){1,128}$`)
	emrIAMName   = regexp.MustCompile(`^[\w+=,.@-]{1,64}$`)
)

func emrRefuse(format string, args ...any) error {
	return Failure("ValidationException", fmt.Sprintf(format, args...))
}

// emrOnly refuses every member of object that is not listed.
func emrOnly(object map[string]any, where string, allowed ...string) error {
	for member := range object {
		ok := false
		for _, name := range allowed {
			ok = ok || member == name
		}
		if !ok {
			return emrRefuse("%s in %s is not supported by the simulator.", member, where)
		}
	}
	return nil
}

func emrWhole(v any) (int64, bool) {
	switch n := v.(type) {
	case int64:
		return n, true
	case int:
		return int64(n), true
	}
	return 0, false
}

// emrRoleName accepts a bare name or, for the service role, the ARN of a
// root-path role of the simulator account. The EC2 role is an instance profile
// name.
func emrRoleName(value string, serviceRole bool) (string, error) {
	name := value
	if serviceRole {
		name = strings.TrimPrefix(value, "arn:aws:iam::000000000000:role/")
	}
	if !emrIAMName.MatchString(name) {
		if serviceRole {
			return "", emrRefuse("ServiceRole must be the name or ARN of a root-path IAM role.")
		}
		return "", emrRefuse("JobFlowRole must be the name of an IAM instance profile.")
	}
	return name, nil
}

// emrPrefix parses one s3://bucket/prefix/ argument.
func emrPrefix(flag, arg string) (bucket, prefix string, err error) {
	value, ok := strings.CutPrefix(arg, flag+"=s3://")
	if !ok {
		return "", "", emrRefuse("Args must be [s3-dist-cp, --src=s3://BUCKET/PREFIX/, --dest=s3://BUCKET/PREFIX/].")
	}
	bucket, prefix, ok = strings.Cut(value, "/")
	if !ok || !emrBucket.MatchString(bucket) || prefix == "" || !strings.HasSuffix(prefix, "/") || len(prefix) > 1024 {
		return "", "", emrRefuse("%s must be a literal s3://BUCKET/PREFIX/ with a non-empty prefix ending in a slash.", flag)
	}
	for _, segment := range strings.Split(strings.TrimSuffix(prefix, "/"), "/") {
		if segment == "" || segment == "." || segment == ".." {
			return "", "", emrRefuse("%s must not contain empty, '.' or '..' path segments.", flag)
		}
	}
	for _, r := range prefix {
		if r < 0x20 || r == 0x7f || r == '*' || r == '?' || r == '\\' || r == '�' {
			return "", "", emrRefuse("%s must be a literal prefix without wildcards, backslashes or control characters.", flag)
		}
	}
	return bucket, prefix, nil
}

// emrStepSpec is one validated S3DistCp step.
type emrStepSpec struct {
	Name, SrcBucket, SrcPrefix, DstBucket, DstPrefix string
}

// emrParseStep validates one StepConfig. The only command the simulator can
// execute is the documented S3DistCp form on command-runner.jar.
func emrParseStep(value any) (emrStepSpec, error) {
	step, _ := value.(map[string]any)
	if err := emrOnly(step, "a step", "Name", "ActionOnFailure", "HadoopJarStep"); err != nil {
		return emrStepSpec{}, err
	}
	if action, _ := step["ActionOnFailure"].(string); action != "CONTINUE" {
		return emrStepSpec{}, emrRefuse("ActionOnFailure must be CONTINUE.")
	}
	jar, _ := step["HadoopJarStep"].(map[string]any)
	if err := emrOnly(jar, "HadoopJarStep", "Jar", "Args"); err != nil {
		return emrStepSpec{}, err
	}
	if name, _ := jar["Jar"].(string); name != emrDistCpCommand {
		return emrStepSpec{}, emrRefuse("Jar must be %s; the simulator runs no other program.", emrDistCpCommand)
	}
	args, _ := jar["Args"].([]any)
	if len(args) != 3 {
		return emrStepSpec{}, emrRefuse("Args must be [s3-dist-cp, --src=s3://BUCKET/PREFIX/, --dest=s3://BUCKET/PREFIX/].")
	}
	for _, a := range args {
		if _, ok := a.(string); !ok {
			return emrStepSpec{}, emrRefuse("Args must be strings.")
		}
	}
	if args[0] != emrDistCpSubcommand {
		return emrStepSpec{}, emrRefuse("Args must start with s3-dist-cp.")
	}
	spec := emrStepSpec{}
	spec.Name, _ = step["Name"].(string)
	var err error
	if spec.SrcBucket, spec.SrcPrefix, err = emrPrefix("--src", args[1].(string)); err != nil {
		return spec, err
	}
	if spec.DstBucket, spec.DstPrefix, err = emrPrefix("--dest", args[2].(string)); err != nil {
		return spec, err
	}
	if spec.SrcBucket == spec.DstBucket && (strings.HasPrefix(spec.SrcPrefix, spec.DstPrefix) || strings.HasPrefix(spec.DstPrefix, spec.SrcPrefix)) {
		return spec, emrRefuse("--src and --dest in one bucket must not overlap.")
	}
	return spec, nil
}

func emrParseSteps(value any, minimum int) ([]emrStepSpec, error) {
	list, _ := value.([]any)
	if len(list) < minimum || len(list) > emrStepsPerRequest {
		return nil, emrRefuse("Steps must hold %d to %d steps.", minimum, emrStepsPerRequest)
	}
	out := make([]emrStepSpec, 0, len(list))
	for _, item := range list {
		spec, err := emrParseStep(item)
		if err != nil {
			return nil, err
		}
		out = append(out, spec)
	}
	return out, nil
}

// emrRunSpec is a validated RunJobFlow request.
type emrRunSpec struct {
	Name, ServiceRole, Profile, GroupName string
	KeepAlive                             bool
	Tags                                  [][2]string
	Steps                                 []emrStepSpec
}

func emrParseRun(input map[string]any) (emrRunSpec, error) {
	var spec emrRunSpec
	if err := emrOnly(input, "RunJobFlow", "Name", "ReleaseLabel", "Instances", "Steps", "JobFlowRole", "ServiceRole", "Tags", "StepConcurrencyLevel"); err != nil {
		return spec, err
	}
	spec.Name, _ = input["Name"].(string)
	if label, _ := input["ReleaseLabel"].(string); label != emrReleaseLabel {
		return spec, emrRefuse("ReleaseLabel must be %s, the only release the simulator emulates.", emrReleaseLabel)
	}
	if level, sent := input["StepConcurrencyLevel"]; sent {
		if n, _ := emrWhole(level); n != 1 {
			return spec, emrRefuse("StepConcurrencyLevel must be 1.")
		}
	}
	role, _ := input["ServiceRole"].(string)
	profile, _ := input["JobFlowRole"].(string)
	if role == "" || profile == "" {
		return spec, emrRefuse("ServiceRole and JobFlowRole are required.")
	}
	var err error
	if spec.ServiceRole, err = emrRoleName(role, true); err != nil {
		return spec, err
	}
	if spec.Profile, err = emrRoleName(profile, false); err != nil {
		return spec, err
	}
	instances, _ := input["Instances"].(map[string]any)
	if err := emrOnly(instances, "Instances", "InstanceGroups", "KeepJobFlowAliveWhenNoSteps", "TerminationProtected"); err != nil {
		return spec, err
	}
	if protected, sent := instances["TerminationProtected"].(bool); sent && protected {
		return spec, emrRefuse("TerminationProtected is not supported by the simulator.")
	}
	spec.KeepAlive, _ = instances["KeepJobFlowAliveWhenNoSteps"].(bool)
	groups, _ := instances["InstanceGroups"].([]any)
	if len(groups) != 1 {
		return spec, emrRefuse("Instances.InstanceGroups must hold exactly one MASTER group.")
	}
	group, _ := groups[0].(map[string]any)
	if err := emrOnly(group, "an instance group", "Name", "Market", "InstanceRole", "InstanceType", "InstanceCount"); err != nil {
		return spec, err
	}
	if count, _ := emrWhole(group["InstanceCount"]); group["InstanceRole"] != "MASTER" || group["InstanceType"] != emrInstanceType || count != 1 {
		return spec, emrRefuse("The instance group must be one MASTER %s instance.", emrInstanceType)
	}
	if market, sent := group["Market"].(string); sent && market != "ON_DEMAND" {
		return spec, emrRefuse("Market must be ON_DEMAND.")
	}
	spec.GroupName, _ = group["Name"].(string)
	tags, _ := input["Tags"].([]any)
	if len(tags) > emrMaxTags {
		return spec, &fault{kind: "validation", message: fmt.Sprintf("At most %d tags are accepted by the simulator.", emrMaxTags)}
	}
	seen := map[string]bool{}
	for _, item := range tags {
		tag, _ := item.(map[string]any)
		if err := emrOnly(tag, "a tag", "Key", "Value"); err != nil {
			return spec, err
		}
		key, _ := tag["Key"].(string)
		value, _ := tag["Value"].(string)
		if !emrTagKey.MatchString(key) || strings.HasPrefix(strings.ToLower(key), "aws:") || len(value) > 256 || seen[key] {
			return spec, emrRefuse("Tag keys must be unique, 1 to 128 characters and must not start with aws:; values hold at most 256.")
		}
		seen[key] = true
		spec.Tags = append(spec.Tags, [2]string{key, value})
	}
	if steps, sent := input["Steps"]; sent {
		if spec.Steps, err = emrParseSteps(steps, 1); err != nil {
			return spec, err
		}
	}
	return spec, nil
}

// emrCheckRun runs before authorization and refuses what cannot be honoured.
func emrCheckRun(input map[string]any) error {
	_, err := emrParseRun(input)
	return err
}

func emrCheckAddSteps(input map[string]any) error {
	if err := emrOnly(input, "AddJobFlowSteps", "JobFlowId", "Steps"); err != nil {
		return err
	}
	_, err := emrParseSteps(input["Steps"], 1)
	return err
}

func emrCheckCancel(input map[string]any) error {
	ids, _ := input["StepIds"].([]any)
	if len(ids) < 1 || len(ids) > emrMaxCancelIDs {
		return Failure("InvalidRequestException", fmt.Sprintf("StepIds must hold 1 to %d step IDs.", emrMaxCancelIDs))
	}
	return nil
}

func emrCheckTerminate(input map[string]any) error {
	ids, _ := input["JobFlowIds"].([]any)
	if len(ids) < 1 || len(ids) > emrMaxTerminateIDs {
		return emrRefuse("JobFlowIds must hold 1 to %d cluster IDs.", emrMaxTerminateIDs)
	}
	for _, id := range ids {
		if text, _ := id.(string); !emrClusterID.MatchString(text) {
			return emrRefuse("JobFlowIds must be cluster IDs of the form j-XXXXXXXXXXXXX.")
		}
	}
	return nil
}
