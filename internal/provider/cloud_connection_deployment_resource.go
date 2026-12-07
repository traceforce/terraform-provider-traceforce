// Copyright (c) Traceforce, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	traceforce "github.com/traceforce/traceforce-go-sdk"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                   = &cloudConnectionDeploymentResource{}
	_ resource.ResourceWithConfigure      = &cloudConnectionDeploymentResource{}
	_ resource.ResourceWithValidateConfig = &cloudConnectionDeploymentResource{}
)

// cloudConnectionDeploymentResource records in Traceforce the collector
// Terraform created for a cloud connection, and clears it on destroy.
// provider_name picks the id shapes to check and must be the connection's
// cloud (checked before recording).
type cloudConnectionDeploymentResource struct {
	client *traceforce.Client
}

func (r *cloudConnectionDeploymentResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = providerClient(req, resp)
}

type cloudConnectionDeploymentResourceModel struct {
	ConnectionID types.String `tfsdk:"connection_id"`
	ProviderName types.String `tfsdk:"provider_name"`
	CollectorID  types.String `tfsdk:"collector_id"`
	IdentityID   types.String `tfsdk:"identity_id"`
	Regions      types.Set    `tfsdk:"regions"`
	DeployedAt   types.String `tfsdk:"deployed_at"`
}

func (r *cloudConnectionDeploymentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cloud_connection_deployment"
}

func (r *cloudConnectionDeploymentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Records in Traceforce the collector (Lambda / Function App) and the identity deployed for a " +
			"traceforce_cloud_connection. If the deployment is cleared in Traceforce, the next apply records it again. " +
			"Destroy clears it.",
		Attributes: map[string]schema.Attribute{
			"connection_id": schema.StringAttribute{
				Description:   "ID of the traceforce_cloud_connection.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"provider_name": schema.StringAttribute{
				Description: "Cloud of the connection: aws or m365. Set it from the connection: " +
					"traceforce_cloud_connection.<name>.provider_name.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"collector_id": schema.StringAttribute{
				Description: "AWS: Lambda ARN. Microsoft 365: Function App resource ID.",
				Required:    true,
			},
			"identity_id": schema.StringAttribute{
				Description: "AWS: IAM role ARN. Microsoft 365: managed identity object ID.",
				Required:    true,
			},
			"regions": schema.SetAttribute{
				Description: "AWS Regions to send to Traceforce (AWS only, at least one; order does not matter). " +
					"Sent on create, and on each update when set. Terraform does not read them back, so a change made in " +
					"Traceforce or by the collector's uploads does not show in the plan. Leaving it out keeps the regions Traceforce has.",
				Optional:    true,
				ElementType: types.StringType,
			},
			"deployed_at": schema.StringAttribute{
				Description: "When Traceforce recorded this deployment.",
				Computed:    true,
			},
		},
	}
}

// ValidateConfig refuses an unknown cloud, an empty regions set (it would not
// clear the stored regions) and a null or empty region (it would fail or send
// "" at apply).
func (r *cloudConnectionDeploymentResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cloud types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("provider_name"), &cloud)...)
	if !cloud.IsNull() && !cloud.IsUnknown() && !slices.Contains(cloudProviders, cloud.ValueString()) {
		resp.Diagnostics.AddAttributeError(path.Root("provider_name"), "Unknown cloud",
			fmt.Sprintf("provider_name must be one of %s, got %q.", strings.Join(cloudProviders, ", "), cloud.ValueString()))
	}
	var regions types.Set
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("regions"), &regions)...)
	if regions.IsNull() || regions.IsUnknown() {
		return
	}
	if len(regions.Elements()) == 0 {
		resp.Diagnostics.AddAttributeError(path.Root("regions"), "Empty regions",
			"Set at least one region, or leave regions out (the stored regions are kept).")
	}
	for _, e := range regions.Elements() {
		if s, ok := e.(types.String); ok && !s.IsUnknown() && (s.IsNull() || s.ValueString() == "") {
			resp.Diagnostics.AddAttributeError(path.Root("regions"), "Empty region",
				"Each region must be a non-empty string, for example \"us-east-1\".")
			return
		}
	}
}

// backendHint explains an answer that comes from a backend without these routes.
func backendHint(err error) string {
	var apiErr *traceforce.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusMethodNotAllowed ||
		(apiErr.StatusCode == http.StatusNotFound && !traceforce.IsCloudConnectionNotFound(err))) {
		return "\n\nThe Traceforce API at this endpoint has no cloud-connection deployment route; it may be older than this provider. Update the Traceforce backend."
	}
	return ""
}

// Shapes of collector_id and identity_id per cloud.
var deploymentIDPatterns = map[string]struct{ collector, identity *regexp.Regexp }{
	"aws": {
		collector: regexp.MustCompile(`^arn:aws[a-z-]*:lambda:[a-z0-9-]+:\d{12}:function:[A-Za-z0-9_-]+(:[A-Za-z0-9$_-]+)?$`),
		identity:  regexp.MustCompile(`^arn:aws[a-z-]*:iam::\d{12}:role/[\w+=,.@/-]+$`),
	},
	"m365": {
		collector: regexp.MustCompile(`(?i)^/subscriptions/[0-9a-f-]{36}/resourceGroups/[^/]+/providers/Microsoft\.Web/sites/[^/]+$`),
		identity:  regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`),
	},
}

// checkForCloud refuses what does not fit the connection's cloud: regions on
// Microsoft 365, and a collector or identity id of the wrong shape.
func checkForCloud(cloud string, plan *cloudConnectionDeploymentResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics
	if cloud == "m365" && !plan.Regions.IsNull() {
		diags.AddAttributeError(path.Root("regions"), "Regions are AWS only",
			"This connection is Microsoft 365: leave regions out.")
	}
	p, ok := deploymentIDPatterns[cloud]
	if !ok {
		return diags
	}
	if !p.collector.MatchString(plan.CollectorID.ValueString()) {
		diags.AddAttributeError(path.Root("collector_id"), "Invalid collector_id",
			fmt.Sprintf("For a %s connection collector_id must be %s, got %q.", cloud,
				map[string]string{"aws": "a Lambda function ARN", "m365": "a Function App resource ID (/subscriptions/…/providers/Microsoft.Web/sites/…)"}[cloud],
				plan.CollectorID.ValueString()))
	}
	if !p.identity.MatchString(plan.IdentityID.ValueString()) {
		diags.AddAttributeError(path.Root("identity_id"), "Invalid identity_id",
			fmt.Sprintf("For a %s connection identity_id must be %s, got %q.", cloud,
				map[string]string{"aws": "an IAM role ARN", "m365": "a managed identity object ID (GUID)"}[cloud],
				plan.IdentityID.ValueString()))
	}
	return diags
}

// record sends the deployment (create and update) and keeps deployed_at from the answer.
func (r *cloudConnectionDeploymentResource) record(ctx context.Context, plan *cloudConnectionDeploymentResourceModel) diag.Diagnostics {
	var diags diag.Diagnostics
	// The cloud decides what the deployment may carry.
	if diags.Append(checkForCloud(plan.ProviderName.ValueString(), plan)...); diags.HasError() {
		return diags
	}
	client := clientFor(r.client, &diags)
	if client == nil {
		return diags
	}
	// The org token reaches every cloud's connections: a provider_name that is
	// not the connection's cloud is refused here, before anything is recorded.
	current, err := client.GetCloudConnection(plan.ConnectionID.ValueString())
	if err != nil {
		diags.AddError("Error reading cloud connection", err.Error())
		return diags
	}
	if current == nil {
		diags.AddError("Error recording cloud connection deployment",
			fmt.Sprintf("Connection %s was not found in Traceforce (gone or disconnected).", plan.ConnectionID.ValueString()))
		return diags
	}
	if current.Provider != plan.ProviderName.ValueString() {
		diags.AddAttributeError(path.Root("provider_name"), "Wrong cloud",
			fmt.Sprintf("Connection %s is %s, not %s.", current.ID, current.Provider, plan.ProviderName.ValueString()))
		return diags
	}
	// Known at apply (not computed); nil when left out: none sent, the stored ones are kept.
	var regions []string
	diags.Append(plan.Regions.ElementsAs(ctx, &regions, false)...)
	if diags.HasError() {
		return diags
	}
	conn, err := client.PutCloudConnectionDeployment(plan.ConnectionID.ValueString(), traceforce.CloudConnectionDeployment{
		CollectorID: plan.CollectorID.ValueString(),
		IdentityID:  plan.IdentityID.ValueString(),
		Regions:     regions,
	})
	if err != nil {
		diags.AddError("Error recording cloud connection deployment", err.Error()+backendHint(err))
		return diags
	}
	if conn.DeployedAt == nil {
		diags.AddError("Error recording cloud connection deployment",
			fmt.Sprintf("Traceforce answered connection %s without deployed_at, so the deployment was not recorded.", conn.ID))
		return diags
	}
	plan.DeployedAt = types.StringValue(conn.DeployedAt.Format(time.RFC3339))
	return diags
}

func (r *cloudConnectionDeploymentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan cloudConnectionDeploymentResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.record(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data. Regions are not
// refreshed: the collector's uploads may replace them.
func (r *cloudConnectionDeploymentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state cloudConnectionDeploymentResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	client := clientFor(r.client, &resp.Diagnostics)
	if client == nil {
		return
	}
	conn, err := client.GetCloudConnection(state.ConnectionID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Error reading cloud connection", err.Error())
		return
	}
	// Connection gone, or its deployment cleared: the next apply records it again.
	if conn == nil || conn.DeployedAt == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	state.CollectorID = types.StringPointerValue(conn.CollectorID)
	state.IdentityID = types.StringPointerValue(conn.IdentityID)
	state.DeployedAt = types.StringValue(conn.DeployedAt.Format(time.RFC3339))
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *cloudConnectionDeploymentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan cloudConnectionDeploymentResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(r.record(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete clears the deployment in Traceforce (terraform destroy, or the
// resource removed from the configuration). A connection that is gone has
// nothing to clear. The backend must have the deployment DELETE route: a
// plain 404 / 405 stops here with the "update the backend" hint.
func (r *cloudConnectionDeploymentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state cloudConnectionDeploymentResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	client := clientFor(r.client, &resp.Diagnostics)
	if client == nil {
		return
	}
	if _, err := client.DeleteCloudConnectionDeployment(state.ConnectionID.ValueString()); err != nil {
		resp.Diagnostics.AddError("Error clearing cloud connection deployment", err.Error()+backendHint(err))
	}
}
