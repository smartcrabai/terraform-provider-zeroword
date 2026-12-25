package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/smartcrabai/terraform-provider-zeroword/internal/zeroword"
)

const (
	defaultValidationTimeout  = "15m"
	defaultValidationInterval = "30s"
)

// domainValidationResource has no API object of its own: it stands for "the
// Domain has become active", so that other resources can depend on that.
type domainValidationResource struct{ apiResource }

type domainValidationModel struct {
	ID       types.String `tfsdk:"id"`
	DomainID types.String `tfsdk:"domain_id"`
	Timeout  types.String `tfsdk:"timeout"`
	Interval types.String `tfsdk:"interval"`
	Status   types.String `tfsdk:"status"`
}

func newDomainValidationResource() resource.Resource { return &domainValidationResource{} }

func (r *domainValidationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_domain_validation"
}

func (r *domainValidationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	duration := func(description, value string) schema.StringAttribute {
		return schema.StringAttribute{
			Description: description + " A Go duration such as `90s` or `10m`. Defaults to `" + value + "`.",
			Optional:    true,
			Computed:    true,
			Default:     stringdefault.StaticString(value),
			Validators:  []validator.String{positiveDuration{}},
		}
	}
	resp.Schema = schema.Schema{
		Description: "Waits until a `zeroword_domain` is `active`, calling retry-validation until it is. " +
			"Publish the ownership TXT record and the CNAME record of the hostname first, and make this resource " +
			"`depends_on` them. It creates nothing in Zeroword: destroying it only removes it from the state. " +
			"If the domain is no longer `active` at refresh, it is planned for re-creation.",
		Attributes: map[string]schema.Attribute{
			"id":        idAttribute("Same as `domain_id`."),
			"domain_id": immutableString("Domain ID (`dom_...`).", true),
			"timeout":   duration("How long to wait for `active`.", defaultValidationTimeout),
			"interval":  duration("Pause between retry-validation calls.", defaultValidationInterval),
			"status": schema.StringAttribute{
				Description:   "Domain status, `active` once created.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
		},
	}
}

func (r *domainValidationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan domainValidationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Both are known and valid unless they came from values unknown at plan time.
	timeout, err := parsePositiveDuration(plan.Timeout.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("timeout"), "Invalid duration", err.Error())
		return
	}
	interval, err := parsePositiveDuration(plan.Interval.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("interval"), "Invalid duration", err.Error())
		return
	}
	domain := r.waitUntilActive(ctx, plan.DomainID.ValueString(), timeout, interval, &resp.Diagnostics)
	if domain == nil {
		return
	}
	plan.ID = plan.DomainID
	plan.Status = types.StringValue(domain.Status)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// waitUntilActive calls retry-validation every interval until the domain is
// active. It returns nil after adding a diagnostic.
func (r *domainValidationResource) waitUntilActive(ctx context.Context, domainID string, timeout, interval time.Duration, diags *diag.Diagnostics) *zeroword.Domain {
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var (
		last    *zeroword.Domain
		lastErr error
	)
	for {
		err := r.client.RetryDomainValidation(waitCtx, domainID)
		if err == nil || transient(err) {
			domain, getErr := r.client.GetDomain(waitCtx, domainID)
			if getErr == nil {
				last = domain
				if domain.Status == "active" {
					return domain
				}
				if domain.Status == "deleting" {
					diags.AddError("Domain is being deleted", domain.Hostname+" ("+domainID+") cannot be validated.")
					return nil
				}
			}
			err = errors.Join(err, getErr)
		}
		// An error caused by our own deadline says nothing about the API.
		if waitCtx.Err() == nil {
			if err != nil && !transient(err) {
				apiError(diags, "validate domain", err)
				return nil
			}
			lastErr = err
		}
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				diags.AddError("Domain validation interrupted", ctx.Err().Error())
				return nil
			}
			diags.AddError("Timed out waiting for the domain to become active", timeoutDetail(domainID, timeout, last, lastErr))
			return nil
		case <-time.After(interval):
		}
	}
}

// transient reports errors that a later attempt can get past: the API's rate
// limit and server errors.
func transient(err error) bool {
	apiErr, ok := errors.AsType[*zeroword.APIError](err)
	return ok && (apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500)
}

func timeoutDetail(domainID string, timeout time.Duration, domain *zeroword.Domain, lastErr error) string {
	detail := fmt.Sprintf("%s was not active after %s.", domainID, timeout)
	if domain != nil {
		detail = fmt.Sprintf("%s (%s) was not active after %s: status %q.", domain.Hostname, domainID, timeout, domain.Status)
		switch {
		case !domain.OwnershipVerified && domain.VerificationRecordName != nil && domain.VerificationRecordValue != nil:
			detail += fmt.Sprintf("\n\nThe ownership TXT record was not found. Check that this record is published and has propagated:\n  %s TXT %q",
				*domain.VerificationRecordName, *domain.VerificationRecordValue)
		case !domain.OwnershipVerified:
			detail += "\n\nOwnership is not verified."
		default:
			detail += fmt.Sprintf("\n\nOwnership is verified. Check that %s has a DNS-only CNAME record to saas-fallback.zeroword.smartcrab.ai; "+
				"issuing the certificate can also take longer than the timeout.", domain.Hostname)
		}
		if v := string(domain.ValidationErrors); v != "" && v != "null" && v != "[]" {
			detail += "\n\nValidation errors: " + v
		}
	}
	if lastErr != nil {
		detail += "\n\nLast API error: " + lastErr.Error()
	}
	return detail + "\n\nRun terraform apply again to retry, or raise `timeout`."
}

func (r *domainValidationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state domainValidationModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// ImportState sets only the ID.
	if state.DomainID.IsNull() {
		state.DomainID = state.ID
		state.Timeout = types.StringValue(defaultValidationTimeout)
		state.Interval = types.StringValue(defaultValidationInterval)
	}
	domain, err := r.client.GetDomain(ctx, state.DomainID.ValueString())
	if zeroword.IsNotFound(err) {
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		apiError(&resp.Diagnostics, "read domain", err)
		return
	}
	if domain.Status != "active" {
		resp.Diagnostics.AddWarning("Domain is no longer active",
			fmt.Sprintf("%s has status %q. It is planned for validation again.", domain.Hostname, domain.Status))
		resp.State.RemoveResource(ctx)
		return
	}
	state.Status = types.StringValue(domain.Status)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update only changes timeout and interval, which matter at the next creation.
func (r *domainValidationResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan domainValidationModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete has nothing to undo; the framework drops the resource from the state.
func (r *domainValidationResource) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {
}

func (r *domainValidationResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

func parsePositiveDuration(value string) (time.Duration, error) {
	d, err := time.ParseDuration(value)
	if err == nil && d <= 0 {
		err = fmt.Errorf("duration %q must be positive", value)
	}
	return d, err
}

type positiveDuration struct{}

func (positiveDuration) Description(context.Context) string { return "a positive Go duration" }

func (v positiveDuration) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (positiveDuration) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if _, err := parsePositiveDuration(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid duration", err.Error())
	}
}
