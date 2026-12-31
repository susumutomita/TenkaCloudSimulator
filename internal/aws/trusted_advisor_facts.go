package aws

import (
	"context"
	"database/sql"

	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
)

// LocalTrustedAdvisorFacts reads, inside the catalog's transaction, the
// resources that the evaluated Trusted Advisor checks cover: every EC2
// security group of every Region with its inbound rules, whether a
// CloudFormation stack or EC2 owns it, and every S3 bucket with its
// versioning state. It writes nothing.
func LocalTrustedAdvisorFacts(ctx context.Context, tx *sql.Tx) (catalog.TrustedAdvisorFacts, error) {
	var facts catalog.TrustedAdvisorFacts
	groups, err := trustedAdvisorTriples(ctx, tx, `SELECT region, id, stack_id FROM aws_ec2_network_resources WHERE kind=? ORDER BY region, id`, ec2SecurityGroupKind)
	if err != nil {
		return facts, err
	}
	for _, row := range groups {
		group := catalog.TrustedAdvisorSecurityGroup{Region: row[0], ID: row[1]}
		if row[2] == ec2NativeOwner {
			native, err := readEC2NativeSecurityGroup(ctx, tx, group.Region, group.ID)
			if err != nil {
				return facts, err
			}
			group.Name = native.Name
			for _, rule := range native.rules {
				from, to := int(rule.From), int(rule.To)
				switch rule.Protocol {
				case "-1":
					from, to = 0, 65535
				case "tcp", "udp":
				default:
					continue // no ports
				}
				if !rule.Egress && rule.SourceMember() == "CidrIpv4" {
					group.Ingress = append(group.Ingress, catalog.TrustedAdvisorIngress{Protocol: rule.Protocol, FromPort: from, ToPort: to, CIDR: rule.Source})
				}
			}
		} else {
			owned, err := networkRead(ctx, tx, group.Region, group.ID)
			if err != nil {
				return facts, err
			}
			for _, rule := range owned.Ingress {
				if rule.CIDR == "" {
					continue // open to a security group only
				}
				group.Ingress = append(group.Ingress, catalog.TrustedAdvisorIngress{Protocol: rule.Protocol, FromPort: rule.FromPort, ToPort: rule.ToPort, CIDR: rule.CIDR})
			}
		}
		facts.SecurityGroups = append(facts.SecurityGroups, group)
	}
	buckets, err := trustedAdvisorTriples(ctx, tx, `SELECT b.region, b.name, coalesce(c.status,'') FROM buckets b LEFT JOIN aws_s3_config c ON c.bucket=b.name ORDER BY b.name`)
	for _, row := range buckets {
		facts.Buckets = append(facts.Buckets, catalog.TrustedAdvisorBucket{Region: row[0], Name: row[1], Versioning: row[2]})
	}
	return facts, err
}

// trustedAdvisorTriples reads all rows before the caller queries again on the
// same connection.
func trustedAdvisorTriples(ctx context.Context, tx *sql.Tx, query string, args ...any) ([][3]string, error) {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][3]string
	for rows.Next() {
		var row [3]string
		if err := rows.Scan(&row[0], &row[1], &row[2]); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}
