package aws

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ec2InstanceMemory is the memory of the supported types in MiB. All of them run
// on one emulated CPU.
var ec2InstanceMemory = map[string]int{"t3.micro": 1024, "t3.small": 2048, "t3.medium": 4096}

var errInstanceType = errors.New("a local instance supports InstanceType t3.micro, t3.small and t3.medium")

// instanceMetadataHops reads MetadataOptions. Local metadata always requires a
// token, as the Amazon Linux 2023 images do, and those start with two hops.
func instanceMetadataHops(p map[string]any) (uint8, error) {
	options, given := p["MetadataOptions"]
	if !given {
		return 2, nil
	}
	fields, ok := options.(map[string]any)
	if !ok {
		return 0, errors.New("MetadataOptions must be an object")
	}
	hops := uint64(2)
	for key, value := range fields {
		var err error
		switch {
		case key == "HttpTokens" && value == "required", key == "HttpEndpoint" && value == "enabled", key == "HttpProtocolIpv6" && value == "disabled", key == "InstanceMetadataTags" && value == "disabled":
		case key == "HttpPutResponseHopLimit":
			if hops, err = strconv.ParseUint(fmt.Sprint(value), 10, 8); err != nil || hops < 1 || hops > 64 {
				return 0, errors.New("HttpPutResponseHopLimit must be a whole number from 1 to 64")
			}
		default:
			return 0, fmt.Errorf("a local instance does not support this value of MetadataOptions.%s: metadata is served on IPv4, with a token and without tags", key)
		}
	}
	return uint8(hops), nil
}

// stackInstanceInterface reads the one network interface that a template declares
// for an instance. Its subnet and groups take the place of SubnetId and
// SecurityGroupIds; what stays in NetworkInterfaces is AssociatePublicIpAddress.
func stackInstanceInterface(p map[string]any) error {
	raw, given := p["NetworkInterfaces"]
	if !given {
		return nil
	}
	for _, key := range []string{"SubnetId", "SecurityGroupIds"} {
		if _, both := p[key]; both {
			return fmt.Errorf("an instance has either NetworkInterfaces or %s", key)
		}
	}
	list, _ := raw.([]any)
	if len(list) != 1 || object(list[0]) == nil {
		return errors.New("a local instance has one entry in NetworkInterfaces")
	}
	rest := map[string]any{}
	for key, value := range object(list[0]) {
		text, _ := stackScalarText(value)
		switch {
		case key == "SubnetId":
			p["SubnetId"] = value
		case key == "GroupSet":
			p["SecurityGroupIds"] = value
		case key == "AssociatePublicIpAddress":
			rest[key] = value
		case key == "DeviceIndex" && text == "0", key == "DeleteOnTermination" && (value == true || text == "true"):
		default:
			return fmt.Errorf("a local instance does not support this value of NetworkInterfaces.%s: it has a new interface with DeviceIndex 0", key)
		}
	}
	if _, indexed := object(list[0])["DeviceIndex"]; !indexed {
		return errors.New("NetworkInterfaces requires DeviceIndex")
	}
	if _, err := networkBool(rest, "AssociatePublicIpAddress", false); err != nil {
		return err
	}
	p["NetworkInterfaces"] = []any{rest}
	return nil
}

// checkInstanceProperties is for the template and for the launch.
func checkInstanceProperties(p map[string]any) error {
	for key := range p {
		switch key {
		case "ImageId", "InstanceType", "IamInstanceProfile", "SubnetId", "SecurityGroupIds", "Tags", "UserData", "MetadataOptions", "NetworkInterfaces":
		default:
			return fmt.Errorf("unsupported EC2 instance property %s", key)
		}
	}
	return nil
}

func compileStackInstance(stackID, logical string, p map[string]any, attrs map[string]string) (string, error) {
	if err := checkInstanceProperties(p); err != nil {
		return "", err
	}
	for _, key := range []string{"ImageId", "InstanceType", "IamInstanceProfile", "SubnetId", "UserData"} {
		v, ok := p[key].(string)
		if !ok || v == "" {
			return "", fmt.Errorf("instance requires %s", key)
		}
	}
	if _, ok := ec2InstanceMemory[p["InstanceType"].(string)]; !ok {
		return "", errInstanceType
	}
	if _, err := instanceMetadataHops(p); err != nil {
		return "", err
	}
	if _, err := networkTags(p["Tags"]); err != nil {
		return "", err
	}
	if value, err := base64.StdEncoding.Strict().DecodeString(p["UserData"].(string)); err != nil || len(value) > 16384 {
		return "", fmt.Errorf("invalid bounded instance UserData")
	}
	groups, ok := p["SecurityGroupIds"].([]any)
	if !ok || len(groups) == 0 || len(groups) > 5 {
		return "", fmt.Errorf("invalid instance security groups")
	}
	seen := map[string]bool{}
	for _, group := range groups {
		s, ok := group.(string)
		if !ok || s == "" || seen[s] {
			return "", fmt.Errorf("invalid instance security group")
		}
		seen[s] = true
	}
	sum := sha256.Sum256([]byte(stackID + "\x00" + logical))
	id := "i-" + hex.EncodeToString(sum[:])[:17]
	attrs[logical+".PublicDnsName"] = EC2InstancePublicDNSName(id)
	return id, nil
}

// The initial local runtime supports a native same-stack profile only. Its
// existing native IAM admission/readback checks bind the role incarnation; this
// helper never assumes a profile name itself confers PassRole authority.
func stackInstanceRole(record StackRecord, r StackResource) (string, error) {
	name := stringValue(r.Properties["IamInstanceProfile"])
	for _, profile := range record.Resources {
		if profile.Type == "AWS::IAM::InstanceProfile" && profile.PhysicalID == name && profile.NativeIAM != nil && profile.NativeIAM.RoleName != "" {
			return profile.NativeIAM.RoleName, nil
		}
	}
	return "", fmt.Errorf("local instance requires a native same-stack instance profile")
}
func stackInstancePermissions(record StackRecord, r StackResource, deleting bool, authorize func(string, string) error) error {
	instanceARN := networkARN(record.Region, "instance", r.PhysicalID)
	if deleting {
		return authorize("ec2:TerminateInstances", instanceARN)
	}
	role, err := stackInstanceRole(record, r)
	if err != nil {
		return err
	}
	if err = authorize("iam:PassRole", "arn:aws:iam::000000000000:role/"+role); err != nil {
		return err
	}
	// Implicit local NIC/root disk share the instance identity. These are not
	// independent EC2 CRUD resources and never provision AWS infrastructure.
	suffix := strings.TrimPrefix(r.PhysicalID, "i-")
	resources := []string{instanceARN, "arn:aws:ec2:" + record.Region + "::image/" + stringValue(r.Properties["ImageId"]), networkARN(record.Region, "subnet", stringValue(r.Properties["SubnetId"])), networkARN(record.Region, "network-interface", "eni-"+suffix), networkARN(record.Region, "volume", "vol-"+suffix)}
	groups, _ := r.Properties["SecurityGroupIds"].([]any)
	for _, group := range groups {
		resources = append(resources, networkARN(record.Region, "security-group", stringValue(group)))
	}
	for _, resource := range resources {
		if err = authorize("ec2:RunInstances", resource); err != nil {
			return err
		}
	}
	if tags, _ := r.Properties["Tags"].([]any); len(tags) > 0 {
		return authorize("ec2:CreateTags", instanceARN)
	}
	return nil
}

// StackUserData returns the decoded UserData that the one instance in a template
// would have in a stack with that name, with the parameters and functions resolved.
// It creates nothing.
func StackUserData(name, template string, parameters map[string]string) ([]byte, error) {
	record, err := compileStackWithResolvers("ap-northeast-1", name, template, parameters, "CAPABILITY_NAMED_IAM",
		func(_ string, keys map[string]string) (map[string]string, error) {
			values := map[string]string{}
			for name, key := range keys {
				if !strings.HasPrefix(key, "/aws/service/ami-") {
					return nil, fmt.Errorf("parameter %s reads %s, which is only known in a running simulator", name, key)
				}
				values[name] = "ami-00000000000000000"
			}
			return values, nil
		}, nil)
	if err != nil {
		return nil, err
	}
	for _, resource := range record.Resources {
		if encoded, ok := resource.Properties["UserData"].(string); ok && resource.Type == "AWS::EC2::Instance" {
			return base64.StdEncoding.Strict().DecodeString(encoded)
		}
	}
	return nil, errors.New("the template has no AWS::EC2::Instance with UserData")
}
