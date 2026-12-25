package catalog

import (
	"database/sql"
	"regexp"
	"slices"
)

const (
	// Quotas from "Amazon Elastic Kubernetes Service endpoints and quotas".
	eksFargateProfileQuota  = 10
	eksFargateSelectorQuota = 5
	eksFargateLabelQuota    = 5
	// eksFargateLabel is on every Pod that a Fargate profile schedules. A Pod that
	// is created with it asks for that one profile.
	eksFargateLabel = "eks.amazonaws.com/fargate-profile"
)

// A selector has the characters that Kubernetes allows, and * and ? as
// wildcards.
var (
	eksSelectorNamespace = regexp.MustCompile(`^[a-z0-9*?]([-a-z0-9*?]{0,61}[a-z0-9*?])?$`)
	eksSelectorKey       = regexp.MustCompile(`^[-A-Za-z0-9_./*?]{1,317}$`)
	eksSelectorValue     = regexp.MustCompile(`^[-A-Za-z0-9_.*?]{0,63}$`)
)

// eksFargateSelectors validates the selectors of a new Fargate profile.
func eksFargateSelectors(cluster string, given any) ([]any, error) {
	selectors, _ := given.([]any)
	if len(selectors) == 0 {
		return nil, eksInvalid(cluster, "Specify at least one selector: a Fargate profile without one matches no Pod.")
	}
	if len(selectors) > eksFargateSelectorQuota {
		return nil, eksLimit(cluster, "A Fargate profile can have at most %d selectors.", eksFargateSelectorQuota)
	}
	for _, item := range selectors {
		selector, _ := item.(map[string]any)
		if !eksSelectorNamespace.MatchString(dataText(selector["namespace"])) {
			return nil, eksInvalid(cluster, "Each selector needs a namespace: lowercase letters, digits and hyphens, at most 63 characters, with * and ? as wildcards.")
		}
		labels, _ := selector["labels"].(map[string]any)
		if len(labels) > eksFargateLabelQuota {
			return nil, eksLimit(cluster, "A selector can have at most %d label pairs.", eksFargateLabelQuota)
		}
		for key, value := range labels {
			if !eksSelectorKey.MatchString(key) || !eksSelectorValue.MatchString(dataText(value)) {
				return nil, eksInvalid(cluster, "The label %q of a selector is not a Kubernetes label with * and ? as wildcards.", key)
			}
		}
	}
	return selectors, nil
}

func eksCreateFargateProfile(q *request) (map[string]any, error) {
	in := q.input
	cluster, name, role := dataText(in["clusterName"]), dataText(in["fargateProfileName"]), dataText(in["podExecutionRoleArn"])
	// AWS documents no rule for the name. It becomes the value of a Pod label.
	if len(name) > 63 || !eksName.MatchString(name) {
		return nil, eksInvalid(cluster, "The Fargate profile name must start with a letter or digit, followed by letters, digits, hyphens and underscores, at most 63 characters.")
	}
	if !eksRoleARN.MatchString(role) {
		return nil, eksInvalid(cluster, "podExecutionRoleArn must be the ARN of an IAM role.")
	}
	selectors, err := eksFargateSelectors(cluster, in["selectors"])
	if err != nil {
		return nil, err
	}
	subnets := eksStrings(in["subnets"])
	for _, subnet := range subnets {
		if subnet == "" {
			return nil, eksInvalid(cluster, "Subnet IDs must not be empty.")
		}
		if err := eksText(cluster, "subnets", subnet); err != nil {
			return nil, err
		}
	}
	if err := eksReservedTags(cluster, in); err != nil {
		return nil, err
	}
	id := newID("uuid", "")
	arn := q.eksCapacityARN(eksFargateProfiles, cluster, name, id)
	if err := q.authorize(q.eksClusterARN(cluster)); err != nil {
		return nil, err
	}
	tags, err := q.eksTagsOnCreate(arn)
	if err != nil {
		return nil, err
	}
	if err := q.authorizeAction("iam:PassRole", role); err != nil {
		return nil, err
	}
	now := q.now()
	doc := map[string]any{"fargateProfileName": name, "fargateProfileArn": arn, "clusterName": cluster, "podExecutionRoleArn": role,
		"selectors": selectors, "createdAt": eksStamp(now), "status": "CREATING", eksReadyAt: eksStamp(now.Add(eksSettle))}
	if len(subnets) != 0 {
		doc["subnets"] = eksAnyStrings(subnets)
	}
	created := row{Parent: cluster, ID: id, Name: name, ARN: arn, Document: doc, Tags: tags}
	out, err := q.eksAdd(eksFargateProfiles, eksFargateProfileQuota, created, func(tx *sql.Tx, _ row) error {
		deleting, err := q.eksDeletingProfile(tx, cluster)
		if err == nil && deleting != "" {
			return eksState(cluster, "Fargate profile %s of the cluster is DELETING. Wait until it is deleted before you create another one.", deleting)
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return q.eksOutput("fargateProfile", out), nil
}

// eksDeletingProfile names the Fargate profile of a cluster that is being
// deleted. A cluster has at most one.
func (q *request) eksDeletingProfile(tx *sql.Tx, cluster string) (string, error) {
	profiles, err := list(tx, "eks", q.region, eksFargateProfiles.kind, cluster)
	for _, profile := range profiles {
		if status, _ := eksPhase(profile.Document, q.now()); status == "DELETING" {
			return profile.Name, nil
		}
	}
	return "", err
}

func eksDescribeFargateProfile(q *request) (map[string]any, error) {
	r, err := q.eksFind(eksFargateProfiles)
	if err != nil {
		return nil, err
	}
	return q.eksOutput("fargateProfile", r), nil
}

func eksListFargateProfiles(q *request) (map[string]any, error) {
	return q.eksNames(eksFargateProfiles, "fargateProfileNames")
}

// eksDeleteFargateProfile starts the deletion of a profile. Its Pods that have
// not ended stop at once, and the worker places them again.
func eksDeleteFargateProfile(q *request) (map[string]any, error) {
	found, err := q.eksFind(eksFargateProfiles)
	if err != nil {
		return nil, err
	}
	var stopped []string
	err = q.commit(func(tx *sql.Tx) error {
		r, err := q.eksStillThere(tx, eksFargateProfiles, found)
		if err != nil {
			return err
		}
		deleting, err := q.eksDeletingProfile(tx, r.Parent)
		if err != nil {
			return err
		}
		if deleting != "" {
			f := eksFault("validation", "ClientException", r.Parent, "", "Fargate profile %s of the cluster is DELETING. Only one can be deleted at a time.", deleting)
			f.fields["fargateProfileName"] = r.Name
			return f
		}
		r.Document[eksDeleteAt], r.Document["status"] = eksStamp(q.now()), "DELETING"
		if err := updateRow(tx, r); err != nil {
			return err
		}
		found = r
		stopped, err = q.kubeLeaveProfile(tx, r)
		return err
	})
	if err != nil {
		return nil, err
	}
	q.e.kubeStop(stopped)
	wake(q.e.eksWake)
	return q.eksOutput("fargateProfile", found), nil
}

// eksProfileFor chooses the ACTIVE Fargate profile that runs a new Pod of a
// namespace: the one its label asks for, else the first by name that matches.
// Without one it returns no row. It takes no transaction, because the wildcards
// of many selectors take time.
func (q *request) eksProfileFor(cluster, namespace string, labels map[string]string) (chosen row, err error) {
	profiles, err := list(q.e.store.db, "eks", q.region, eksFargateProfiles.kind, cluster)
	if err != nil {
		return row{}, err
	}
	asked := labels[eksFargateLabel]
	for _, profile := range profiles {
		if (chosen.Name == "" || profile.Name < chosen.Name) && (asked == "" || asked == profile.Name) && q.eksSchedules(profile) && eksSelects(profile, namespace, labels) {
			chosen = profile
		}
	}
	return chosen, nil
}

func (q *request) eksSchedules(profile row) bool {
	status, _ := eksPhase(profile.Document, q.now())
	return status == "ACTIVE"
}

// eksSelects reports whether a selector of the profile has the namespace and
// only labels that the Pod has.
func eksSelects(profile row, namespace string, labels map[string]string) bool {
	return slices.ContainsFunc(refItems(profile.Document, "selectors[]"), func(item any) bool {
		selector, _ := item.(map[string]any)
		if !latticeGlob(dataText(selector["namespace"]), namespace) {
			return false
		}
		wanted, _ := selector["labels"].(map[string]any)
		for key, value := range wanted {
			found := false
			for k, v := range labels {
				found = found || latticeGlob(key, k) && latticeGlob(dataText(value), v)
			}
			if !found {
				return false
			}
		}
		return true
	})
}

// eksEndpoint is where the Kubernetes API of a cluster answers, seen from the
// caller of DescribeCluster.
func (q *request) eksEndpoint(cluster string) string {
	scheme := "http://"
	if q.tls {
		scheme = "https://"
	}
	return scheme + q.host + KubernetesPath + q.region + "/" + cluster
}
