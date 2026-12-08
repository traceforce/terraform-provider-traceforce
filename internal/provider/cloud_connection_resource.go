// Copyright (c) Traceforce, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	traceforce "github.com/traceforce/traceforce-go-sdk"
)

// Ensure the implementation satisfies the expected interfaces.
var (
	_ resource.Resource                   = &cloudConnectionResource{}
	_ resource.ResourceWithConfigure      = &cloudConnectionResource{}
	_ resource.ResourceWithImportState    = &cloudConnectionResource{}
	_ resource.ResourceWithValidateConfig = &cloudConnectionResource{}
)

// cloudProviders are the clouds with a customer-hosted collector.
var cloudProviders = []string{"aws", "m365"}

// cloudConnectionResource registers a customer cloud account (AWS account or
// Microsoft 365 tenant) with Traceforce at the start of terraform apply, and
// disconnects it on destroy. Every call uses the provider's API client: an
// API client's org token reaches the connections of every cloud.
type cloudConnectionResource struct {
	client *traceforce.Client
}

func (r *cloudConnectionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	r.client = providerClient(req, resp)
}

// providerClient is the provider's API client, once the provider is configured.
func providerClient(req resource.ConfigureRequest, resp *resource.ConfigureResponse) *traceforce.Client {
	if req.ProviderData == nil {
		return nil
	}
	client, ok := req.ProviderData.(*traceforce.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Provider Configuration",
			"An error occurred while configuring the provider. Please contact support if this persists.")
	}
	return client
}

// clientFor is the API client, or nil with the error added.
func clientFor(client *traceforce.Client, diags *diag.Diagnostics) *traceforce.Client {
	if client == nil {
		diags.AddError("Unable to log in to Traceforce", "the Traceforce provider is not configured")
	}
	return client
}

type cloudConnectionResourceModel struct {
	ID            types.String `tfsdk:"id"`
	ProviderName  types.String `tfsdk:"provider_name"`
	Account       types.String `tfsdk:"account"`
	Name          types.String `tfsdk:"name"`
	ModuleVersion types.String `tfsdk:"module_version"`
	ModuleCommit  types.String `tfsdk:"module_commit"`
	Status        types.String `tfsdk:"status"`
}

func (r *cloudConnectionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_cloud_connection"
}

func (r *cloudConnectionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	resp.Schema = schema.Schema{
		Description: "A customer cloud account Traceforce collects from. Registered at the start of apply; disconnected on destroy. " +
			"If this organization already has the account (e.g. from an earlier collector, or a lost state), apply takes that " +
			"connection over and warns. Import an existing connection as <cloud>/<id>, e.g. aws/<id>. " +
			"Use an API client login in the provider (client_id + client_secret): the provider gets its org token at " +
			"every run, and it reaches the connections of every cloud. A device-scoped api_key is refused by Traceforce " +
			"(HTTP 403) only at apply.",
		Attributes: map[string]schema.Attribute{
			// "provider" is reserved in Terraform resource blocks.
			"provider_name": schema.StringAttribute{
				Description:   "Cloud: aws or m365.",
				Required:      true,
				PlanModifiers: replace,
			},
			"account": schema.StringAttribute{
				Description: "AWS account ID or Microsoft 365 tenant ID (stored in lowercase; a change of case only is not a new account).",
				Required:    true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplaceIf(
					func(_ context.Context, req planmodifier.StringRequest, resp *stringplanmodifier.RequiresReplaceIfFuncResponse) {
						resp.RequiresReplace = !strings.EqualFold(req.StateValue.ValueString(), req.PlanValue.ValueString())
					},
					"A different account replaces the connection; the same account in other case is updated in place.",
					"A different account replaces the connection; the same account in other case is updated in place.",
				)},
			},
			"name": schema.StringAttribute{
				Description: "Name shown on the connection card until the collector's first upload, which may replace it. " +
					"Removing it sends no name, so Traceforce keeps the current one.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"module_version": schema.StringAttribute{
				Description: "Collector bundle version, e.g. 1.2.0. Apply fails when it is older than the minimum Traceforce accepts.",
				Required:    true,
			},
			"module_commit": schema.StringAttribute{
				Description: "Git commit of that bundle.",
				Optional:    true,
			},
			// The following attributes are computed.
			"id": schema.StringAttribute{
				Description:   "System generated ID of the connection.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"status": schema.StringAttribute{
				Description: "pending (no upload yet), connected, or failed (the last upload carried an error).",
				Computed:    true,
			},
		},
	}
}

// ValidateConfig refuses, before anything is sent: a cloud without a
// collector; an empty module_commit (Traceforce stores no commit, so it would
// never match); an empty name (no name is sent, so the state would keep ""
// while Traceforce keeps the old name, with no diff ever).
func (r *cloudConnectionResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cloud, commit, name, account, version types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("provider_name"), &cloud)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("module_commit"), &commit)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("name"), &name)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("account"), &account)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("module_version"), &version)...)
	// Required, but "" passes Terraform's own check and Traceforce refuses it only at apply.
	if !account.IsUnknown() && strings.TrimSpace(account.ValueString()) == "" {
		resp.Diagnostics.AddAttributeError(path.Root("account"), "Empty account", "Set the AWS account ID or Microsoft 365 tenant ID.")
	}
	if !version.IsUnknown() && strings.TrimSpace(version.ValueString()) == "" {
		resp.Diagnostics.AddAttributeError(path.Root("module_version"), "Empty module_version", "Set the collector bundle version, e.g. 1.2.0.")
	}
	if !commit.IsNull() && !commit.IsUnknown() && commit.ValueString() == "" {
		resp.Diagnostics.AddAttributeError(path.Root("module_commit"), "Empty module_commit",
			"Set a commit, or leave module_commit out (e.g. module_commit = var.commit == \"\" ? null : var.commit).")
	}
	if !name.IsNull() && !name.IsUnknown() && name.ValueString() == "" {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Empty name",
			"Set a name, or leave name out to keep the current name.")
	}
	if cloud.IsNull() || cloud.IsUnknown() {
		return
	}
	for _, p := range cloudProviders {
		if cloud.ValueString() == p {
			return
		}
	}
	resp.Diagnostics.AddAttributeError(path.Root("provider_name"), "Unknown cloud",
		fmt.Sprintf("provider_name must be one of %s, got %q.", strings.Join(cloudProviders, ", "), cloud.ValueString()))
}

// fromAnswer fills what Traceforce decides (id, status) after a register;
// the configured values stay as planned, so Terraform never sees a planned
// value change. The name is filled only when it is not configured (computed).
func fromAnswer(m *cloudConnectionResourceModel, conn *traceforce.CloudConnection) {
	m.ID = types.StringValue(conn.ID)
	m.Status = types.StringValue(string(conn.Status))
	if m.Name.IsUnknown() {
		m.Name = types.StringPointerValue(conn.Name)
	}
}

// fromAPI refreshes the model with what Traceforce stores (Read and import),
// so a change made elsewhere shows in the next plan. The account is kept as
// written when it differs only in case (Traceforce stores it in lowercase).
// The name is only filled when the model has none (import): the collector's
// uploads may replace it, so refreshing it would plan a change on every run.
func fromAPI(m *cloudConnectionResourceModel, conn *traceforce.CloudConnection) {
	m.ProviderName = types.StringValue(conn.Provider)
	if !strings.EqualFold(m.Account.ValueString(), conn.Account) {
		m.Account = types.StringValue(conn.Account)
	}
	if m.Name.IsNull() || m.Name.IsUnknown() {
		m.Name = types.StringPointerValue(conn.Name)
	}
	m.ModuleVersion = types.StringPointerValue(conn.ModuleVersion)
	m.ModuleCommit = types.StringPointerValue(conn.ModuleCommit)
	fromAnswer(m, conn)
}

// register sends the plan to Traceforce, for create and update alike: the API
// keeps one row per org + cloud + account, so registering again returns the
// same connection. The name is sent only when the configuration sets it (the
// plan holds the old state value when it does not).
func (r *cloudConnectionResource) register(ctx context.Context, config tfsdk.Config, plan cloudConnectionResourceModel) (*traceforce.CloudConnection, diag.Diagnostics) {
	var name types.String
	diags := config.GetAttribute(ctx, path.Root("name"), &name)
	if diags.HasError() {
		return nil, diags
	}
	client := clientFor(r.client, &diags)
	if client == nil {
		return nil, diags
	}
	conn, err := client.CreateCloudConnection(traceforce.CreateCloudConnectionRequest{
		Provider:      plan.ProviderName.ValueString(),
		Account:       plan.Account.ValueString(),
		Name:          name.ValueString(), // "" when not configured: no name sent
		ModuleVersion: plan.ModuleVersion.ValueString(),
		ModuleCommit:  plan.ModuleCommit.ValueString(),
	})
	if err != nil {
		registerFailed(&diags, plan.ModuleVersion.ValueString(), err)
		return nil, diags
	}
	return conn, diags
}

// registerFailed reports a failed register; a bundle below the minimum (HTTP 426) gets its own message.
func registerFailed(diags *diag.Diagnostics, moduleVersion string, err error) {
	var apiErr *traceforce.APIError
	if errors.As(err, &apiErr) && apiErr.Code == traceforce.CodeCollectorTooOld {
		diags.AddAttributeError(path.Root("module_version"), "Collector bundle too old",
			fmt.Sprintf("Collector bundle %s is older than the minimum Traceforce accepts. Download the latest collector "+
				"from Traceforce and apply again. Nothing was changed.\n\n%s", moduleVersion, err))
		return
	}
	diags.AddError("Error registering cloud connection", err.Error())
}

// takenOver warns that Create found the account registered before (e.g. by an
// earlier collector, or a lost state): this configuration now manages it.
func takenOver(conn *traceforce.CloudConnection) diag.Diagnostics {
	var diags diag.Diagnostics
	if !conn.Created {
		diags.AddWarning("Cloud connection already registered",
			fmt.Sprintf("This organization already had %s account %s (connection %s), so this configuration now manages it. "+
				"If another Terraform state also manages it, remove it from one of them (terraform state rm): "+
				"a destroy in either one disconnects it.", conn.Provider, conn.Account, conn.ID))
	}
	return diags
}

func (r *cloudConnectionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan cloudConnectionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	// A bundle older than the minimum version fails here (HTTP 426), before
	// anything that depends on this resource is created.
	conn, diags := r.register(ctx, req.Config, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(takenOver(conn)...)
	fromAnswer(&plan, conn)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Read refreshes the Terraform state with the latest data.
func (r *cloudConnectionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state cloudConnectionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	client := clientFor(r.client, &resp.Diagnostics)
	if client == nil {
		return
	}
	conn, err := client.GetCloudConnection(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Error reading cloud connection", err.Error())
		return
	}
	// Disconnected or deleted in Traceforce: the next apply registers it again.
	if conn == nil {
		resp.State.RemoveResource(ctx)
		return
	}
	fromAPI(&state, conn)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update registers again: the API keeps the connection's id (one row per org, cloud and account).
func (r *cloudConnectionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan cloudConnectionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	conn, diags := r.register(ctx, req.Config, plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	fromAnswer(&plan, conn)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// Delete disconnects the connection (terraform destroy). Already gone counts as done.
func (r *cloudConnectionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state cloudConnectionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	client := clientFor(r.client, &resp.Diagnostics)
	if client == nil {
		return
	}
	if err := client.DeleteCloudConnection(state.ID.ValueString()); err != nil {
		resp.Diagnostics.AddError("Error disconnecting cloud connection", err.Error())
	}
}

// ImportState takes an existing connection by its cloud and ID:
// terraform import traceforce_cloud_connection.this aws/<id>. The cloud must be
// the connection's own (the org token reaches every cloud's connections).
func (r *cloudConnectionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	cloud, id, ok := strings.Cut(req.ID, "/")
	if !ok || id == "" || !slices.Contains(cloudProviders, cloud) {
		resp.Diagnostics.AddError("Invalid import ID",
			fmt.Sprintf("Use <cloud>/<connection id>, for example aws/3b0c6d1e-1111-4222-8333-444455556666 (cloud: %s). Got %q.",
				strings.Join(cloudProviders, ", "), req.ID))
		return
	}
	client := clientFor(r.client, &resp.Diagnostics)
	if client == nil {
		return
	}
	current, err := client.GetCloudConnection(id)
	if err != nil {
		resp.Diagnostics.AddError("Error reading cloud connection", err.Error())
		return
	}
	if current == nil {
		resp.Diagnostics.AddError("Cloud connection not found",
			fmt.Sprintf("Connection %s was not found in Traceforce (gone or disconnected).", id))
		return
	}
	if current.Provider != cloud {
		resp.Diagnostics.AddError("Wrong cloud", fmt.Sprintf("Connection %s is %s, not %s.", id, current.Provider, cloud))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("provider_name"), cloud)...)
}
