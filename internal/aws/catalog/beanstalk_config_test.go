package catalog

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// option builds the Query pairs of one OptionSettings (or other list) element.
func option(member string, i int, namespace, name string, value ...string) []string {
	prefix := fmt.Sprintf("%s.member.%d.", member, i)
	out := []string{prefix + "Namespace", namespace, prefix + "OptionName", name}
	if len(value) > 0 {
		out = append(out, prefix+"Value", value[0])
	}
	return out
}

func join(parts ...[]string) []string {
	var out []string
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// settingsOf maps "namespace/name" to the value of a ConfigurationSettingsDescription.
func settingsOf(n *xnode) map[string]string {
	out := map[string]string{}
	for _, m := range n.get("OptionSettings").all("member") {
		out[m.get("Namespace").text+"/"+m.get("OptionName").text] = m.get("Value").text
	}
	return out
}

const stack = "64bit Amazon Linux 2023 v6.1.0 running Python 3.12"

func templatePairs(name string, extra ...string) []string {
	return append([]string{"ApplicationName", "shop", "TemplateName", name, "SolutionStackName", stack}, extra...)
}

func (h *harness) describeSettings(pairs ...string) *xnode {
	h.t.Helper()
	items := h.beanstalk("DescribeConfigurationSettings", pairs...).result(h.t, "DescribeConfigurationSettings").get("ConfigurationSettings").all("member")
	if len(items) != 1 {
		h.t.Fatalf("DescribeConfigurationSettings %v: %d sets", pairs, len(items))
	}
	return items[0]
}

func TestBeanstalkConfigurationTemplatesOverTheWire(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	h.now = time.Date(2026, 12, 13, 1, 2, 3, 456000000, time.UTC)
	beanstalkFixture(h)
	created := h.beanstalk("CreateConfigurationTemplate", templatePairs("base", join(
		[]string{"Description", "base settings", "Tags.member.1.Key", "team", "Tags.member.1.Value", "web"},
		option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "8"),
		option("OptionSettings", 2, beanstalkPropertyNS, "DB_HOST", "db.local"),
		option("OptionSettings", 3, beanstalkPropertyNS, "MODE", "a=b 'quoted' \"x\""))...)...).result(t, "CreateConfigurationTemplate")
	got := settingsOf(created)
	if created.get("TemplateName").text != "base" || created.get("ApplicationName").text != "shop" || created.get("EnvironmentName") != nil ||
		created.get("DeploymentStatus") != nil || created.get("SolutionStackName").text != stack || created.get("Description").text != "base settings" ||
		created.get("DateCreated").text != "2026-12-13T01:02:03.456Z" || created.get("DateUpdated") == nil {
		t.Fatalf("create %v", created)
	}
	want := map[string]string{"aws:autoscaling:asg/MaxSize": "8", "aws:autoscaling:asg/MinSize": "1", "aws:elasticbeanstalk:command/DeploymentPolicy": "AllAtOnce",
		"aws:elasticbeanstalk:command/IgnoreHealthCheck": "false", "aws:elasticbeanstalk:command/Timeout": "600", "aws:elasticbeanstalk:environment/EnvironmentType": "LoadBalanced",
		beanstalkPropertyNS + "/DB_HOST": "db.local", beanstalkPropertyNS + "/MODE": "a=b 'quoted' \"x\""}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("effective settings %v", got)
	}
	arn := "arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/shop/base"
	if tags := h.beanstalk("ListTagsForResource", "ResourceArn", arn).result(t, "ListTagsForResource").get("ResourceTags").all("member"); len(tags) != 1 || tags[0].get("Value").text != "web" {
		t.Fatalf("template tags %v", tags)
	}
	if read := settingsOf(h.describeSettings("ApplicationName", "shop", "TemplateName", "base")); fmt.Sprint(read) != fmt.Sprint(want) {
		t.Fatalf("read back %v", read)
	}

	// UpdateConfigurationTemplate removes first, then sets; a general option
	// removed returns to its default; property keys that differ only by case
	// are one property.
	h.now = h.now.Add(time.Minute)
	updated := h.beanstalk("UpdateConfigurationTemplate", join([]string{"ApplicationName", "shop", "TemplateName", "base", "Description", "v2"},
		option("OptionsToRemove", 1, "aws:autoscaling:asg", "MaxSize"),
		option("OptionsToRemove", 2, beanstalkPropertyNS, "mode"),
		option("OptionSettings", 1, beanstalkPropertyNS, "db_host", "other"),
		option("OptionSettings", 2, "aws:elasticbeanstalk:environment", "EnvironmentType", "SingleInstance"))...).result(t, "UpdateConfigurationTemplate")
	got = settingsOf(updated)
	if got["aws:autoscaling:asg/MaxSize"] != "4" || got[beanstalkPropertyNS+"/db_host"] != "other" || got[beanstalkPropertyNS+"/DB_HOST"] != "" ||
		got[beanstalkPropertyNS+"/MODE"] != "" || got["aws:elasticbeanstalk:environment/EnvironmentType"] != "SingleInstance" || updated.get("Description").text != "v2" ||
		updated.get("DateUpdated").text != "2026-12-13T01:03:03.456Z" || updated.get("DateCreated").text != "2026-12-13T01:02:03.456Z" {
		t.Fatalf("update %v", got)
	}

	// A template built from another one copies its platform and settings; one
	// built from an environment copies the environment's.
	copied := h.beanstalk("CreateConfigurationTemplate", join([]string{"ApplicationName", "shop", "TemplateName", "copy", "SourceConfiguration.TemplateName", "base"},
		option("OptionSettings", 1, "aws:elasticbeanstalk:command", "Timeout", "30"))...).result(t, "CreateConfigurationTemplate")
	if c := settingsOf(copied); c[beanstalkPropertyNS+"/db_host"] != "other" || c["aws:elasticbeanstalk:command/Timeout"] != "30" || copied.get("SolutionStackName").text != stack {
		t.Fatalf("copy %v", c)
	}
	h.beanstalk("CreateApplication", "ApplicationName", "blog").result(t, "CreateApplication")
	elsewhere := h.beanstalk("CreateConfigurationTemplate", "ApplicationName", "blog", "TemplateName", "from-shop",
		"SourceConfiguration.ApplicationName", "shop", "SourceConfiguration.TemplateName", "copy").result(t, "CreateConfigurationTemplate")
	if settingsOf(elsewhere)["aws:elasticbeanstalk:command/Timeout"] != "30" {
		t.Fatalf("cross-application copy %v", elsewhere)
	}
	apps := h.beanstalk("DescribeApplications", "ApplicationNames.member.1", "shop").result(t, "DescribeApplications").get("Applications").all("member")
	if names := apps[0].get("ConfigurationTemplates").all("member"); len(names) != 2 || names[0].text != "base" || names[1].text != "copy" {
		t.Fatalf("DescribeApplications templates %v", apps[0])
	}

	// An environment launched from a template gets a copy of its settings
	// and platform and names the template.
	env := h.beanstalk("CreateEnvironment", join([]string{"ApplicationName", "shop", "EnvironmentName", "shop-prod", "TemplateName", "base"},
		option("OptionSettings", 1, "aws:autoscaling:asg", "MinSize", "2"),
		option("OptionsToRemove", 1, beanstalkPropertyNS, "DB_HOST"))...).result(t, "CreateEnvironment")
	if env.get("TemplateName").text != "base" || env.get("SolutionStackName").text != stack || env.get("OptionSettings") != nil {
		t.Fatalf("environment from template %v", env)
	}
	envSettings := settingsOf(h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-prod"))
	if envSettings["aws:autoscaling:asg/MinSize"] != "2" || envSettings["aws:elasticbeanstalk:environment/EnvironmentType"] != "SingleInstance" || envSettings[beanstalkPropertyNS+"/db_host"] != "" {
		t.Fatalf("environment settings %v", envSettings)
	}
	described := h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-prod")
	if described.get("EnvironmentName").text != "shop-prod" || described.get("TemplateName") != nil || described.get("DeploymentStatus") != nil {
		t.Fatalf("environment configuration set %v", described)
	}
	// A template built from a live environment copies its configuration.
	id := env.get("EnvironmentId").text
	fromEnv := h.beanstalk("CreateConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "snapshot", "EnvironmentId", id).result(t, "CreateConfigurationTemplate")
	if fmt.Sprint(settingsOf(fromEnv)) != fmt.Sprint(envSettings) || fromEnv.get("SolutionStackName").text != stack {
		t.Fatalf("template from environment %v", fromEnv)
	}

	// Deleting the template leaves the environment's copy as it was.
	h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "base").result(t, "DeleteConfigurationTemplate")
	if after := settingsOf(h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-prod")); fmt.Sprint(after) != fmt.Sprint(envSettings) {
		t.Fatalf("deleting the template changed the environment: %v", after)
	}
	expectFault(t, h.beanstalk("DescribeConfigurationSettings", "ApplicationName", "shop", "TemplateName", "base"), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("ListTagsForResource", "ResourceArn", arn), 400, "ResourceNotFoundException")

	// A configuration change deploys like a version and fails: the
	// environment keeps its configuration and an ERROR event says so.
	h.now = h.now.Add(beanstalkWindow)
	updating := h.beanstalk("UpdateEnvironment", join([]string{"EnvironmentName", "shop-prod"}, option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "9"))...).result(t, "UpdateEnvironment")
	if updating.get("Status").text != "Updating" || updating.get("Health").text != "Grey" {
		t.Fatalf("configuration update %v", updating)
	}
	h.now = h.now.Add(beanstalkWindow)
	if after := settingsOf(h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-prod")); fmt.Sprint(after) != fmt.Sprint(envSettings) {
		t.Fatalf("a failed configuration deployment changed the settings: %v", after)
	}
	events := h.beanstalk("DescribeEvents", "EnvironmentName", "shop-prod", "Severity", "ERROR").result(t, "DescribeEvents").get("Events").all("member")
	if len(events) != 2 || !strings.HasPrefix(events[0].get("Message").text, "Failed to deploy the configuration change:") {
		t.Fatalf("configuration failure events %v", events)
	}
	// A template of the application can be deployed and fails the same way;
	// a version with a configuration change names both.
	h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "TemplateName", "copy").result(t, "UpdateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("UpdateEnvironment", join([]string{"EnvironmentName", "shop-prod", "VersionLabel", "v2"}, option("OptionsToRemove", 1, "aws:autoscaling:asg", "MinSize"))...).result(t, "UpdateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	events = h.beanstalk("DescribeEvents", "EnvironmentName", "shop-prod", "Severity", "ERROR").result(t, "DescribeEvents").get("Events").all("member")
	if len(events) != 4 || !strings.HasPrefix(events[0].get("Message").text, "Failed to deploy application version v2 and the configuration change:") || events[0].get("VersionLabel").text != "v2" {
		t.Fatalf("combined failure events %v", events)
	}
	if after := settingsOf(h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-prod")); fmt.Sprint(after) != fmt.Sprint(envSettings) {
		t.Fatalf("settings changed after failed deployments: %v", after)
	}
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "TemplateName", "from-shop"), 400, "InvalidParameterValue")

	// DeleteApplication removes the application's templates, in this Region only.
	h.beanstalkIn("ap-northeast-1", "CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	h.beanstalkIn("ap-northeast-1", "CreateConfigurationTemplate", templatePairs("copy")...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("DeleteApplication", "ApplicationName", "shop", "TerminateEnvByForce", "true").result(t, "DeleteApplication")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='configurationTemplate' AND region='us-east-1'"); n != 1 {
		t.Fatalf("templates left after DeleteApplication: %d", n)
	}
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='configurationTemplate' AND region='ap-northeast-1'"); n != 1 {
		t.Fatalf("the other Region lost its template: %d", n)
	}
}

func TestBeanstalkConfigurationOptionsDescribeTheServedSet(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	all := h.beanstalk("DescribeConfigurationOptions", "SolutionStackName", stack).result(t, "DescribeConfigurationOptions")
	options := all.get("Options").all("member")
	if all.get("SolutionStackName").text != stack || len(options) != len(beanstalkOptions) {
		t.Fatalf("options for a stack %v", all)
	}
	byName := map[string]*xnode{}
	for _, o := range options {
		byName[o.get("Namespace").text+"/"+o.get("Name").text] = o
	}
	max := byName["aws:autoscaling:asg/MaxSize"]
	if max.get("DefaultValue").text != "4" || max.get("MinValue").text != "0" || max.get("MaxValue").text != "10000" || max.get("UserDefined").text != "false" ||
		max.get("ValueType").text != "Scalar" || max.get("ValueOptions") != nil || max.get("ChangeSeverity") != nil {
		t.Fatalf("MaxSize %v", max)
	}
	policy := byName["aws:elasticbeanstalk:command/DeploymentPolicy"]
	if values := policy.get("ValueOptions").all("member"); len(values) != 5 || policy.get("DefaultValue").text != "AllAtOnce" || policy.get("MinValue") != nil {
		t.Fatalf("DeploymentPolicy %v", policy)
	}
	filtered := h.beanstalk("DescribeConfigurationOptions", join([]string{"PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/Python-3.12"},
		option("Options", 1, "aws:elasticbeanstalk:command", "Timeout"), option("Options", 2, "aws:none", "Nothing"))...).result(t, "DescribeConfigurationOptions")
	if got := filtered.get("Options").all("member"); len(got) != 1 || got[0].get("Name").text != "Timeout" || filtered.get("PlatformArn") == nil || filtered.get("SolutionStackName") != nil {
		t.Fatalf("filtered %v", filtered)
	}
	// An environment's or template's own properties are user-defined options.
	h.beanstalk("CreateConfigurationTemplate", templatePairs("base", option("OptionSettings", 1, beanstalkPropertyNS, "API_KEY_NAME", "x")...)...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("CreateEnvironment", join(envPairs("shop-prod"), option("OptionSettings", 1, beanstalkPropertyNS, "PORT", "8080"))...).result(t, "CreateEnvironment")
	for _, pairs := range [][]string{{"ApplicationName", "shop", "TemplateName", "base"}, {"EnvironmentName", "shop-prod"}, {"ApplicationName", "shop", "EnvironmentName", "shop-prod"}} {
		reply := h.beanstalk("DescribeConfigurationOptions", pairs...).result(t, "DescribeConfigurationOptions")
		got := reply.get("Options").all("member")
		last := got[len(got)-1]
		if len(got) != len(beanstalkOptions)+1 || last.get("UserDefined").text != "true" || last.get("Namespace").text != beanstalkPropertyNS || reply.get("SolutionStackName").text != stack {
			t.Fatalf("options of %v: %v", pairs, reply)
		}
	}
	for name, pairs := range map[string][]string{
		"nothing":            nil,
		"two targets":        {"SolutionStackName", stack, "PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/P"},
		"template no app":    {"TemplateName", "base"},
		"missing template":   {"ApplicationName", "shop", "TemplateName", "none"},
		"missing env":        {"EnvironmentName", "none-env"},
		"bad platform":       {"PlatformArn", "python"},
		"resource name":      join([]string{"SolutionStackName", stack}, []string{"Options.member.1.ResourceName", "r", "Options.member.1.Namespace", "aws:autoscaling:asg", "Options.member.1.OptionName", "MinSize"}),
		"env from other app": {"ApplicationName", "blog", "EnvironmentName", "shop-prod"},
	} {
		if reply := h.beanstalk("DescribeConfigurationOptions", pairs...); reply.status != 400 {
			t.Errorf("%s: %d %s", name, reply.status, reply.raw)
		}
	}
	expectFault(t, h.beanstalk("DescribeConfigurationOptions"), 400, "MissingRequiredParameter")
	expectFault(t, h.beanstalk("DescribeConfigurationOptions", "SolutionStackName", stack, "EnvironmentName", "shop-prod"), 400, "InvalidParameterCombination")
	expectFault(t, h.beanstalk("DescribeConfigurationSettings", "ApplicationName", "shop"), 400, "MissingRequiredParameter")
	expectFault(t, h.beanstalk("DescribeConfigurationSettings", "ApplicationName", "shop", "TemplateName", "base", "EnvironmentName", "shop-prod"), 400, "InvalidParameterCombination")
	expectFault(t, h.beanstalk("DescribeConfigurationSettings", "ApplicationName", "blog", "EnvironmentName", "shop-prod"), 400, "InvalidParameterValue")
}

func TestBeanstalkConfigurationRefusalsChangeNothing(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateConfigurationTemplate", templatePairs("base")...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	snapshot := func() string {
		var sum string
		if err := h.db.QueryRow("SELECT group_concat(arn || document || tags || generation) FROM aws_catalog_resources").Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(sum, h.rows("SELECT count(*) FROM aws_eb_events"))
	}
	before := snapshot()
	bigValue := strings.Repeat("v", beanstalkPropertyBytes-len("BIG=")+1)
	badSettings := map[string][]string{
		"unknown namespace":   option("OptionSettings", 1, "aws:ec2:instances", "InstanceTypes", "t3.micro"),
		"unknown option":      option("OptionSettings", 1, "aws:autoscaling:asg", "Cooldown", "300"),
		"above range":         option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "10001"),
		"below range":         option("OptionSettings", 1, "aws:elasticbeanstalk:command", "Timeout", "0"),
		"signed":              option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "+5"),
		"negative":            option("OptionSettings", 1, "aws:autoscaling:asg", "MinSize", "-1"),
		"too many digits":     option("OptionSettings", 1, "aws:autoscaling:asg", "MinSize", "000001"),
		"decimal":             option("OptionSettings", 1, "aws:elasticbeanstalk:command", "Timeout", "1.5"),
		"enum case":           option("OptionSettings", 1, "aws:elasticbeanstalk:environment", "EnvironmentType", "singleinstance"),
		"enum value":          option("OptionSettings", 1, "aws:elasticbeanstalk:command", "IgnoreHealthCheck", "yes"),
		"key with space":      option("OptionSettings", 1, beanstalkPropertyNS, "has space", "v"),
		"key with symbol":     option("OptionSettings", 1, beanstalkPropertyNS, "k#x", "v"),
		"key non-ascii":       option("OptionSettings", 1, beanstalkPropertyNS, "clé", "v"),
		"value with NUL":      option("OptionSettings", 1, beanstalkPropertyNS, "K", "a\x00b"),
		"value with tab":      option("OptionSettings", 1, beanstalkPropertyNS, "K", "a\tb"),
		"value with newline":  option("OptionSettings", 1, beanstalkPropertyNS, "K", "a\nb"),
		"value with symbol":   option("OptionSettings", 1, beanstalkPropertyNS, "K", "a#b"),
		"no value":            option("OptionSettings", 1, beanstalkPropertyNS, "K"),
		"no namespace":        {"OptionSettings.member.1.OptionName", "K", "OptionSettings.member.1.Value", "v"},
		"resource name":       join(option("OptionSettings", 1, "aws:autoscaling:asg", "MinSize", "1"), []string{"OptionSettings.member.1.ResourceName", "r"}),
		"remove with value":   option("OptionsToRemove", 1, beanstalkPropertyNS, "K", "v"),
		"remove unknown":      option("OptionsToRemove", 1, "aws:autoscaling:asg", "Cooldown"),
		"properties too long": option("OptionSettings", 1, beanstalkPropertyNS, "BIG", bigValue),
	}
	for name, settings := range badSettings {
		for _, call := range []struct {
			action string
			pairs  []string
		}{
			{"CreateConfigurationTemplate", templatePairs("new")},
			{"UpdateConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "base"}},
			{"CreateEnvironment", envPairs("shop-new")},
			{"UpdateEnvironment", []string{"EnvironmentName", "shop-prod"}},
		} {
			if name == "remove with value" || name == "remove unknown" || !strings.HasPrefix(settings[0], "OptionSettings") {
				if call.action == "CreateConfigurationTemplate" {
					continue
				}
			}
			expectFault(t, h.beanstalk(call.action, append(append([]string{}, call.pairs...), settings...)...), 400, "InvalidParameterValue")
		}
	}
	// The size limit is exact: 4096 bytes of key=value strings are accepted.
	fits := strings.Repeat("v", beanstalkPropertyBytes-len("BIG="))
	h.beanstalk("CreateConfigurationTemplate", templatePairs("fits", option("OptionSettings", 1, beanstalkPropertyNS, "BIG", fits)...)...).result(t, "CreateConfigurationTemplate")
	expectFault(t, h.beanstalk("UpdateConfigurationTemplate", join([]string{"ApplicationName", "shop", "TemplateName", "fits"}, option("OptionSettings", 1, beanstalkPropertyNS, "X", ""))...), 400, "InvalidParameterValue")
	h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "fits").result(t, "DeleteConfigurationTemplate")
	for name, call := range map[string][]string{
		"duplicate":        templatePairs("base"),
		"slash":            templatePairs("a/b"),
		"long name":        templatePairs(strings.Repeat("t", 101)),
		"missing app":      {"ApplicationName", "none", "TemplateName", "t", "SolutionStackName", stack},
		"missing source":   {"ApplicationName", "shop", "TemplateName", "t", "SourceConfiguration.TemplateName", "none"},
		"source other app": {"ApplicationName", "shop", "TemplateName", "t", "SourceConfiguration.ApplicationName", "none", "SourceConfiguration.TemplateName", "base"},
		"source no name":   {"ApplicationName", "shop", "TemplateName", "t", "SourceConfiguration.ApplicationName", "shop"},
		"missing env":      {"ApplicationName", "shop", "TemplateName", "t", "EnvironmentId", "e-aaaaaaaaaa"},
		"empty env":        {"ApplicationName", "shop", "TemplateName", "t", "EnvironmentId", ""},
		"empty stack":      {"ApplicationName", "shop", "TemplateName", "t", "SolutionStackName", ""},
		"bad platform":     {"ApplicationName", "shop", "TemplateName", "t", "PlatformArn", "python"},
		"long description": templatePairs("t", "Description", strings.Repeat("d", 201)),
	} {
		if reply := h.beanstalk("CreateConfigurationTemplate", call...); reply.status != 400 || reply.code() != "InvalidParameterValue" {
			t.Errorf("%s: %d %s", name, reply.status, reply.raw)
		}
	}
	expectFault(t, h.beanstalk("CreateConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "t"), 400, "MissingRequiredParameter")
	expectFault(t, h.beanstalk("CreateConfigurationTemplate", templatePairs("t", "PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/P")...), 400, "InvalidParameterCombination")
	expectFault(t, h.beanstalk("CreateConfigurationTemplate", templatePairs("t", "SourceConfiguration.TemplateName", "base")...), 400, "InvalidParameterCombination")
	expectFault(t, h.beanstalk("UpdateConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "none"), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("UpdateConfigurationTemplate", "ApplicationName", "none", "TemplateName", "base"), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "none"), 400, "InvalidParameterValue")
	// An environment takes exactly one of a solution stack, a platform and a template of its own application.
	for name, pairs := range map[string][]string{
		"stack and template":    envPairs("shop-new", "TemplateName", "base"),
		"platform and template": {"ApplicationName", "shop", "EnvironmentName", "shop-new", "PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/P", "TemplateName", "base"},
		"missing template":      {"ApplicationName", "shop", "EnvironmentName", "shop-new", "TemplateName", "none"},
		"empty template":        {"ApplicationName", "shop", "EnvironmentName", "shop-new", "TemplateName", ""},
	} {
		if reply := h.beanstalk("CreateEnvironment", pairs...); reply.status != 400 || reply.code() != "InvalidParameterValue" {
			t.Errorf("%s: %d %s", name, reply.status, reply.raw)
		}
	}
	h.beanstalk("CreateApplication", "ApplicationName", "blog").result(t, "CreateApplication")
	h.beanstalk("CreateConfigurationTemplate", "ApplicationName", "blog", "TemplateName", "other", "SolutionStackName", stack).result(t, "CreateConfigurationTemplate")
	expectFault(t, h.beanstalk("CreateEnvironment", "ApplicationName", "shop", "EnvironmentName", "shop-new", "TemplateName", "other"), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "TemplateName", "other"), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "TemplateName", ""), 400, "InvalidParameterValue")
	h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "blog", "TemplateName", "other").result(t, "DeleteConfigurationTemplate")
	h.beanstalk("DeleteApplication", "ApplicationName", "blog").result(t, "DeleteApplication")
	if after := snapshot(); after != before {
		t.Fatalf("a refused configuration request changed state")
	}
}

func TestBeanstalkConfigurationTemplateLimitIsPerRegion(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateApplication", "ApplicationName", "blog").result(t, "CreateApplication")
	for i := 0; i < beanstalkMaxTemplates; i++ {
		app := "shop"
		if i%2 == 1 {
			app = "blog"
		}
		h.beanstalk("CreateConfigurationTemplate", "ApplicationName", app, "TemplateName", fmt.Sprintf("t%04d", i), "SolutionStackName", stack).result(t, "CreateConfigurationTemplate")
	}
	expectFault(t, h.beanstalk("CreateConfigurationTemplate", templatePairs("over")...), 400, "TooManyConfigurationTemplatesException")
	h.beanstalkIn("ap-northeast-1", "CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	h.beanstalkIn("ap-northeast-1", "CreateConfigurationTemplate", templatePairs("over")...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "t0000").result(t, "DeleteConfigurationTemplate")
	h.beanstalk("CreateConfigurationTemplate", templatePairs("over")...).result(t, "CreateConfigurationTemplate")
	expectFault(t, h.beanstalk("CreateConfigurationTemplate", templatePairs("over2")...), 400, "TooManyConfigurationTemplatesException")
}

func TestBeanstalkConfigurationIsIsolatedByRegion(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateConfigurationTemplate", templatePairs("base")...).result(t, "CreateConfigurationTemplate")
	id := h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment").get("EnvironmentId").text
	h.beanstalkIn("ap-northeast-1", "CreateApplication", "ApplicationName", "shop").result(t, "CreateApplication")
	for _, call := range []struct {
		action string
		pairs  []string
	}{
		{"DescribeConfigurationSettings", []string{"ApplicationName", "shop", "TemplateName", "base"}},
		{"DescribeConfigurationSettings", []string{"ApplicationName", "shop", "EnvironmentName", "shop-prod"}},
		{"DescribeConfigurationOptions", []string{"ApplicationName", "shop", "TemplateName", "base"}},
		{"DescribeConfigurationOptions", []string{"EnvironmentName", "shop-prod"}},
		{"UpdateConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "base", "Description", "x"}},
		{"DeleteConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "base"}},
		{"CreateConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "t", "SourceConfiguration.TemplateName", "base"}},
		{"CreateConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "t", "EnvironmentId", id}},
		{"CreateEnvironment", []string{"ApplicationName", "shop", "EnvironmentName", "shop-prod", "TemplateName", "base"}},
	} {
		expectFault(t, h.beanstalkIn("ap-northeast-1", call.action, call.pairs...), 400, "InvalidParameterValue")
	}
	if names := h.beanstalkIn("ap-northeast-1", "DescribeApplications").result(t, "DescribeApplications").get("Applications").all("member")[0].get("ConfigurationTemplates"); names != nil && len(names.kids) != 0 {
		t.Fatalf("the other Region lists this Region's templates: %v", names)
	}
	h.beanstalk("DescribeConfigurationSettings", "ApplicationName", "shop", "TemplateName", "base").result(t, "DescribeConfigurationSettings")
}

func TestBeanstalkConfigurationAuthorizationPrecedesDisclosureAndMutation(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateConfigurationTemplate", templatePairs("base")...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	snapshot := func() string {
		var sum string
		if err := h.db.QueryRow("SELECT group_concat(arn || document || tags || generation) FROM aws_catalog_resources").Scan(&sum); err != nil {
			t.Fatal(err)
		}
		return sum
	}
	before := snapshot()
	template := "arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/shop/base"
	env := "arn:aws:elasticbeanstalk:us-east-1:000000000000:environment/shop/shop-prod"
	cases := []struct {
		action, resource string
		pairs            []string
	}{
		{"CreateConfigurationTemplate", "arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/shop/new", templatePairs("new")},
		{"CreateConfigurationTemplate", "arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/none/new", []string{"ApplicationName", "none", "TemplateName", "new", "SolutionStackName", stack}},
		{"UpdateConfigurationTemplate", template, []string{"ApplicationName", "shop", "TemplateName", "base", "Description", "x"}},
		{"UpdateConfigurationTemplate", "arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/shop/none", []string{"ApplicationName", "shop", "TemplateName", "none", "Description", "x"}},
		{"DeleteConfigurationTemplate", template, []string{"ApplicationName", "shop", "TemplateName", "base"}},
		{"DeleteConfigurationTemplate", "arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/shop/none", []string{"ApplicationName", "shop", "TemplateName", "none"}},
		{"DescribeConfigurationSettings", template, []string{"ApplicationName", "shop", "TemplateName", "base"}},
		{"DescribeConfigurationSettings", env, []string{"ApplicationName", "shop", "EnvironmentName", "shop-prod"}},
		{"DescribeConfigurationSettings", "arn:aws:elasticbeanstalk:us-east-1:000000000000:environment/shop/none", []string{"ApplicationName", "shop", "EnvironmentName", "none"}},
		{"DescribeConfigurationOptions", template, []string{"ApplicationName", "shop", "TemplateName", "base"}},
		{"DescribeConfigurationOptions", env, []string{"ApplicationName", "shop", "EnvironmentName", "shop-prod"}},
		{"DescribeConfigurationOptions", "arn:aws:elasticbeanstalk:us-east-1:000000000000:environment/*/shop-prod", []string{"EnvironmentName", "shop-prod"}},
		{"DescribeConfigurationOptions", "arn:aws:elasticbeanstalk:us-east-1::solutionstack/" + stack, []string{"SolutionStackName", stack}},
		{"DescribeConfigurationOptions", "arn:aws:elasticbeanstalk:us-east-1::platform/P", []string{"PlatformArn", "arn:aws:elasticbeanstalk:us-east-1::platform/P"}},
	}
	for _, tc := range cases {
		// Allowed: the action is checked on exactly this resource and nothing else.
		h.policy.calls = nil
		h.engine.cfg.Authorize = func(_ context.Context, principal, action, resource string) (string, error) {
			h.policy.mu.Lock()
			h.policy.calls = append(h.policy.calls, action+" "+resource)
			h.policy.mu.Unlock()
			return "implicitDeny", nil
		}
		implicit := h.beanstalk(tc.action, tc.pairs...)
		h.engine.cfg.Authorize = h.policy.authorize
		if implicit.status != 403 || implicit.header.Get("X-Simulator-IAM-Decision") != "implicitDeny" {
			t.Errorf("%s %v implicit deny: %d %s", tc.action, tc.pairs, implicit.status, implicit.raw)
		}
		if len(h.policy.calls) != 1 || h.policy.calls[0] != "elasticbeanstalk:"+tc.action+" "+tc.resource {
			t.Errorf("%s %v authorized %v", tc.action, tc.pairs, h.policy.calls)
		}
		// Explicit deny on the action, and on this resource alone.
		for _, key := range []string{"elasticbeanstalk:" + tc.action, "elasticbeanstalk:" + tc.action + " " + tc.resource} {
			h.policy.deny[key] = true
			reply := h.beanstalk(tc.action, tc.pairs...)
			delete(h.policy.deny, key)
			if reply.status != 403 || reply.code() != "AccessDenied" || reply.header.Get("X-Simulator-IAM-Decision") != "explicit-deny" {
				t.Errorf("%s %v deny %s: %d %s", tc.action, tc.pairs, key, reply.status, reply.raw)
			}
		}
	}
	if after := snapshot(); after != before {
		t.Fatal("a denied call changed state")
	}
	// Allowed calls check only their own action.
	h.policy.calls = nil
	h.beanstalk("CreateConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "tagged2", "SourceConfiguration.TemplateName", "base", "Tags.member.1.Key", "a", "Tags.member.1.Value", "b").result(t, "CreateConfigurationTemplate")
	h.beanstalk("CreateEnvironment", "ApplicationName", "shop", "EnvironmentName", "shop-new", "TemplateName", "base").result(t, "CreateEnvironment")
	if fmt.Sprint(h.policy.calls) != fmt.Sprint([]string{
		"simulator-admin elasticbeanstalk:CreateConfigurationTemplate arn:aws:elasticbeanstalk:us-east-1:000000000000:configurationtemplate/shop/tagged2",
		"simulator-admin elasticbeanstalk:CreateEnvironment arn:aws:elasticbeanstalk:us-east-1:000000000000:environment/shop/shop-new",
	}) {
		t.Errorf("authorization calls %v", h.policy.calls)
	}
}

func TestBeanstalkConfigurationSurvivesRestartAndOldRows(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateConfigurationTemplate", templatePairs("base", option("OptionSettings", 1, beanstalkPropertyNS, "K", "v")...)...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("CreateEnvironment", join(envPairs("shop-prod"), option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "6"))...).result(t, "CreateEnvironment")
	h.beanstalk("CreateEnvironment", envPairs("shop-old")...).result(t, "CreateEnvironment")
	reopened, err := New(h.db, h.engine.cfg, []*Service{elasticBeanstalk})
	if err != nil {
		t.Fatal(err)
	}
	h.engine = reopened
	if got := settingsOf(h.describeSettings("ApplicationName", "shop", "TemplateName", "base")); got[beanstalkPropertyNS+"/K"] != "v" {
		t.Fatalf("template after restart %v", got)
	}
	if got := settingsOf(h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-prod")); got["aws:autoscaling:asg/MaxSize"] != "6" {
		t.Fatalf("environment after restart %v", got)
	}
	// Rows written by the release before configuration existed: an
	// environment document without OptionSettings or TemplateName, and an
	// application without templates. They load with default settings, and
	// they can still be updated, terminated and deleted.
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='environment' AND name='shop-old' AND json_type(document,'$.OptionSettings') IS NULL AND json_type(document,'$.TemplateName') IS NULL"); n != 1 {
		t.Fatal("an environment created without settings stored a settings member")
	}
	old := settingsOf(h.describeSettings("ApplicationName", "shop", "EnvironmentName", "shop-old"))
	if old["aws:autoscaling:asg/MaxSize"] != "4" || len(old) != len(beanstalkOptions) {
		t.Fatalf("old environment settings %v", old)
	}
	h.now = h.now.Add(beanstalkWindow)
	h.beanstalk("UpdateEnvironment", join([]string{"EnvironmentName", "shop-old"}, option("OptionsToRemove", 1, beanstalkPropertyNS, "K"))...).result(t, "UpdateEnvironment")
	h.beanstalk("CreateApplication", "ApplicationName", "legacy").result(t, "CreateApplication")
	if apps := h.beanstalk("DescribeApplications", "ApplicationNames.member.1", "legacy").result(t, "DescribeApplications").get("Applications").all("member"); len(apps) != 1 {
		t.Fatalf("legacy application %v", apps)
	}
	h.beanstalk("DeleteApplication", "ApplicationName", "legacy").result(t, "DeleteApplication")
	if fresh := newHarness(t, elasticBeanstalk); fresh.rows("SELECT count(*) FROM aws_catalog_resources") != 0 {
		t.Fatal("start-up wrote rows")
	}
}

func TestBeanstalkDamagedConfigurationFailsClosed(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateConfigurationTemplate", templatePairs("base")...).result(t, "CreateConfigurationTemplate")
	h.beanstalk("CreateEnvironment", join(envPairs("shop-prod"), option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "6"))...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	for _, damage := range []string{
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.OptionSettings','oops')",
		"UPDATE aws_catalog_resources SET document=json_set(document,'$.OptionSettings',json('[{\"Namespace\":1}]'))",
	} {
		inject(t, h.db, damage+" WHERE kind IN ('environment','configurationTemplate')")
		before := h.rows("SELECT sum(generation) FROM aws_catalog_resources")
		for _, call := range []struct {
			action string
			pairs  []string
		}{
			{"DescribeConfigurationSettings", []string{"ApplicationName", "shop", "TemplateName", "base"}},
			{"DescribeConfigurationSettings", []string{"ApplicationName", "shop", "EnvironmentName", "shop-prod"}},
			{"DescribeConfigurationOptions", []string{"EnvironmentName", "shop-prod"}},
			{"UpdateConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "base", "Description", "x"}},
			{"CreateConfigurationTemplate", []string{"ApplicationName", "shop", "TemplateName", "t", "SourceConfiguration.TemplateName", "base"}},
			{"CreateEnvironment", []string{"ApplicationName", "shop", "EnvironmentName", "shop-new", "TemplateName", "base"}},
			{"UpdateEnvironment", join([]string{"EnvironmentName", "shop-prod"}, option("OptionSettings", 1, "aws:autoscaling:asg", "MaxSize", "7"))},
		} {
			if reply := h.beanstalk(call.action, call.pairs...); reply.status != 500 {
				t.Errorf("%s on %q: %d %s", call.action, damage, reply.status, reply.raw)
			}
		}
		if after := h.rows("SELECT sum(generation) FROM aws_catalog_resources"); after != before {
			t.Fatal("a failed call changed a damaged row")
		}
	}
	// DescribeApplications reports a storage failure instead of an empty template list.
	inject(t, h.db, "UPDATE aws_catalog_resources SET document='{' WHERE kind='configurationTemplate'")
	if reply := h.beanstalk("DescribeApplications"); reply.status != 500 {
		t.Errorf("DescribeApplications with a damaged template row: %d %s", reply.status, reply.raw)
	}
}

func TestBeanstalkConcurrentConfigurationWritesNeverFail(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	var wg sync.WaitGroup
	statuses := make(chan int, 128)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			statuses <- h.beanstalk("CreateConfigurationTemplate", templatePairs("shared")...).status
			statuses <- h.beanstalk("UpdateConfigurationTemplate", join([]string{"ApplicationName", "shop", "TemplateName", "shared"}, option("OptionSettings", 1, beanstalkPropertyNS, fmt.Sprintf("K%d", i), "v"))...).status
			statuses <- h.beanstalk("UpdateApplication", "ApplicationName", "shop", "Description", fmt.Sprint(i)).status
			statuses <- h.beanstalk("DescribeApplications").status
			statuses <- h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "TemplateName", "shared").status
			statuses <- h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "shared").status
		}(i)
	}
	wg.Wait()
	close(statuses)
	counts := map[int]int{}
	for status := range statuses {
		counts[status]++
	}
	if counts[500] != 0 || counts[200] == 0 {
		t.Fatalf("concurrent configuration writes answered %v", counts)
	}
	if h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='configurationTemplate'") > 1 {
		t.Fatal("two templates share a name")
	}
}

// A storage fault at any step of a template write leaves the store as it was.
func TestBeanstalkConfigurationWritesAreAtomicUnderStorageFaults(t *testing.T) {
	cases := map[string]func(h *harness) queryReply{
		"create": func(h *harness) queryReply {
			return h.beanstalk("CreateConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "copy", "SourceConfiguration.TemplateName", "base", "Tags.member.1.Key", "a", "Tags.member.1.Value", "b")
		},
		"update": func(h *harness) queryReply {
			return h.beanstalk("UpdateConfigurationTemplate", join([]string{"ApplicationName", "shop", "TemplateName", "base"}, option("OptionSettings", 1, "aws:autoscaling:asg", "MinSize", "2"))...)
		},
		"delete": func(h *harness) queryReply {
			return h.beanstalk("DeleteConfigurationTemplate", "ApplicationName", "shop", "TemplateName", "base")
		},
		"environment": func(h *harness) queryReply {
			return h.beanstalk("CreateEnvironment", join([]string{"ApplicationName", "shop", "EnvironmentName", "shop-new", "TemplateName", "base"}, option("OptionSettings", 1, beanstalkPropertyNS, "K", "v"))...)
		},
		"configure": func(h *harness) queryReply {
			return h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "TemplateName", "base")
		},
	}
	for name, call := range cases {
		t.Run(name, func(t *testing.T) {
			sweepFaultsMode(t, faultAtomic, func(t *testing.T, db *sql.DB) func(context.Context) error {
				h := &harness{t: t, db: db, policy: &policy{deny: map[string]bool{}}, now: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)}
				engine, err := New(db, Config{Regions: []string{"us-east-1"}, Account: "000000000000", DefaultPrincipal: "simulator-admin", Authorize: h.policy.authorize, Now: func() time.Time { return h.now }}, []*Service{elasticBeanstalk})
				if err != nil {
					t.Fatal(err)
				}
				h.engine = engine
				beanstalkFixture(h)
				h.beanstalk("CreateConfigurationTemplate", templatePairs("base")...).result(t, "CreateConfigurationTemplate")
				h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
				h.now = h.now.Add(beanstalkWindow)
				return func(context.Context) error {
					r := call(h)
					if r.status == 200 {
						return nil
					}
					if r.status != 500 {
						t.Fatalf("storage fault misreported: %d %s", r.status, r.raw)
					}
					return fmt.Errorf("%s: %s", name, r.raw)
				}
			})
		})
	}
}

// An empty OptionSettings or OptionsToRemove list asks for no configuration
// change, so a description update stays immediate and starts no deployment.
func TestBeanstalkEmptyConfigurationListsStartNoDeployment(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	h.beanstalk("CreateEnvironment", envPairs("shop-prod")...).result(t, "CreateEnvironment")
	h.now = h.now.Add(beanstalkWindow)
	before := h.rows("SELECT count(*) FROM aws_eb_events")
	got := h.beanstalk("UpdateEnvironment", "EnvironmentName", "shop-prod", "Description", "d", "OptionSettings", "", "OptionsToRemove", "").result(t, "UpdateEnvironment")
	if got.get("Status").text != "Ready" || h.rows("SELECT count(*) FROM aws_eb_events WHERE severity='ERROR'") != 1 || h.rows("SELECT count(*) FROM aws_eb_events") != before+1 {
		t.Fatalf("an empty configuration list started a deployment: %v", got)
	}
}

// Refusals the generic decoder or the handler answers before anything is stored.
func TestBeanstalkConfigurationEdgeRefusals(t *testing.T) {
	h := newHarness(t, elasticBeanstalk)
	beanstalkFixture(h)
	var many []string
	for i := 1; i <= 51; i++ {
		many = append(many, fmt.Sprintf("Tags.member.%d.Key", i), fmt.Sprintf("k%d", i), fmt.Sprintf("Tags.member.%d.Value", i), "v")
	}
	expectFault(t, h.beanstalk("CreateConfigurationTemplate", templatePairs("t", many...)...), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("DescribeConfigurationOptions", "SolutionStackName", ""), 400, "InvalidParameterValue")
	expectFault(t, h.beanstalk("DescribeConfigurationOptions", "SolutionStackName", strings.Repeat("s", 201)), 400, "InvalidParameterValue")
	h.beanstalk("DescribeConfigurationOptions", "SolutionStackName", strings.Repeat("s", 200)).result(t, "DescribeConfigurationOptions")
	h.beanstalk("CreateConfigurationTemplate", templatePairs("t")...).result(t, "CreateConfigurationTemplate")
	expectFault(t, h.beanstalk("UpdateConfigurationTemplate", join([]string{"ApplicationName", "shop", "TemplateName", "t"}, option("OptionsToRemove", 1, "aws:autoscaling:asg", "MinSize", "1"))...), 400, "InvalidParameterValue")
	if n := h.rows("SELECT count(*) FROM aws_catalog_resources WHERE kind='configurationTemplate'"); n != 1 {
		t.Fatalf("templates %d", n)
	}
}
