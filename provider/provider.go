// Package provider exposes the Braintrust Terraform provider for embedded consumers.
package provider

import (
	internalprovider "github.com/braintrustdata/terraform-provider-braintrust/internal/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider"
)

// New returns a provider factory suitable for Terraform plugin servers and
// embedded consumers such as upjet. The version identifies the provider build.
func New(version string) func() provider.Provider {
	return internalprovider.New(version)
}
