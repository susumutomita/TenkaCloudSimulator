package main

import (
	"github.com/susumutomita/TenkaCloudSimulator/internal/aws/catalog"
	"github.com/susumutomita/TenkaCloudSimulator/internal/azure/entraclaims"
)

// checkHandedOver holds what the synthetic Entra tells applications about its
// members against the AWS operations that applications pass it to. Every
// identity has the same length and alphabet, so one stands for all.
func checkHandedOver() error {
	const tenant, object = "02a94351-0532-4f1f-b1bd-d7362471dd30", "ae64c6ed-b921-462c-98c9-d620c2b3e7cd"
	email, err := entraclaims.SyntheticEmail(tenant, object)
	if err != nil {
		return err
	}
	const cognito = "cognito-idp"
	return catalog.CheckHandedOver(
		catalog.HandedOver{Service: cognito, Operation: "CreateIdentityProvider", Members: []string{"IdpIdentifiers"}, Value: entraclaims.SyntheticDomain(tenant)},
		catalog.HandedOver{Service: cognito, Operation: "AdminCreateUser", Members: []string{"Username"}, Value: email},
		catalog.HandedOver{Service: cognito, Operation: "AdminCreateUser", Members: []string{"UserAttributes", "Value"}, Value: email},
	)
}
