package provider

import (
	"context"

	"github.com/rushiii/terraform-provider-zabbix/internal/zabbix"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

func setToStringsOptionalUserGroup(ctx context.Context, value types.Set) ([]string, error) {
	if value.IsNull() || value.IsUnknown() {
		return nil, nil
	}
	var list []types.String
	if diag := value.ElementsAs(ctx, &list, false); diag.HasError() {
		return nil, nil
	}
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ValueString())
	}
	return out, nil
}

var (
	_ resource.Resource                = &userGroupResource{}
	_ resource.ResourceWithConfigure   = &userGroupResource{}
	_ resource.ResourceWithImportState = &userGroupResource{}
)

type userGroupResource struct {
	client *zabbix.Client
}

type userGroupResourceModel struct {
	ID                 types.String `tfsdk:"id"`
	Name               types.String `tfsdk:"name"`
	HostGroupReadIDs   types.Set    `tfsdk:"host_group_read_ids"`
}

func NewUserGroupResource() resource.Resource {
	return &userGroupResource{}
}

func (r *userGroupResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_user_group"
}

func (r *userGroupResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Zabbix user group (e.g. for notification recipients).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Name of the user group.",
			},
			"host_group_read_ids": schema.SetAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "IDs of host groups to grant Read permission (\"Autorisation de l'hôte\" in Zabbix UI).",
			},
		},
	}
}

func (r *userGroupResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	providerData, ok := req.ProviderData.(*providerData)
	if !ok || providerData.Client == nil {
		resp.Diagnostics.AddError("Invalid provider", "Zabbix client unavailable.")
		return
	}
	r.client = providerData.Client
}

func (r *userGroupResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan userGroupResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	readIDs, _ := setToStringsOptionalUserGroup(ctx, plan.HostGroupReadIDs)
	id, err := r.client.UserGroupCreate(ctx, plan.Name.ValueString(), readIDs)
	if err != nil {
		resp.Diagnostics.AddError("usergroup.create error", err.Error())
		return
	}
	plan.ID = types.StringValue(id)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *userGroupResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		// Provider configuration not known yet: keep the current state.
		return
	}
	var state userGroupResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	grp, err := r.client.UserGroupGetByID(ctx, state.ID.ValueString())
	if err != nil {
		if zabbix.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("usergroup.get error", err.Error())
		return
	}
	// Read permissions are refreshed when managed (configured) or on import, so that changes
	// made in the Zabbix UI show up as a diff.
	importing := state.Name.IsNull()
	state.Name = types.StringValue(grp.Name)
	if !state.HostGroupReadIDs.IsNull() || importing {
		readIDs := make([]string, 0, len(grp.Rights))
		for _, right := range grp.Rights {
			if right.Permission == zabbix.UsergroupPermissionRead {
				readIDs = append(readIDs, right.ID)
			}
		}
		if importing && len(readIDs) == 0 {
			state.HostGroupReadIDs = types.SetNull(types.StringType)
		} else {
			state.HostGroupReadIDs = stringSetValue(ctx, readIDs)
		}
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *userGroupResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan userGroupResourceModel
	var state userGroupResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	var readIDs []string
	if !plan.HostGroupReadIDs.IsNull() {
		readIDs, _ = setToStringsOptionalUserGroup(ctx, plan.HostGroupReadIDs)
		if readIDs == nil {
			readIDs = []string{}
		}
	} else if !state.HostGroupReadIDs.IsNull() {
		// Removed from the configuration: remove the permissions in Zabbix too.
		readIDs = []string{}
	}
	if err := r.client.UserGroupUpdate(ctx, state.ID.ValueString(), plan.Name.ValueString(), readIDs); err != nil {
		resp.Diagnostics.AddError("usergroup.update error", err.Error())
		return
	}
	plan.ID = state.ID
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *userGroupResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state userGroupResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.UserGroupDelete(ctx, state.ID.ValueString())
	if err != nil && !zabbix.IsNotFound(err) {
		resp.Diagnostics.AddError("usergroup.delete error", err.Error())
	}
}

func (r *userGroupResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}
