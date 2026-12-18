package provider

import (
	"context"
	"strconv"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// Brainstore accepts transaction IDs as unsigned 64-bit integers.
// Keep them as strings in Terraform to avoid precision loss in JSON tooling.
type exportStartXactIDValidator struct{}

func (exportStartXactIDValidator) Description(context.Context) string {
	return "must be a decimal transaction ID between 0 and 18446744073709551615"
}

func (v exportStartXactIDValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v exportStartXactIDValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := strconv.ParseUint(req.ConfigValue.ValueString(), 10, 64); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid Export Starting Transaction ID", v.Description(ctx))
	}
}
