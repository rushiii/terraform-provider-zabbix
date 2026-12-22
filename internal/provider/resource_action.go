package provider

import (
	"context"
	"strings"

	"github.com/rushiii/terraform-provider-zabbix/internal/zabbix"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringdefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &actionResource{}
	_ resource.ResourceWithConfigure   = &actionResource{}
	_ resource.ResourceWithImportState = &actionResource{}
)

type actionResource struct {
	client *zabbix.Client
}

type actionResourceModel struct {
	ID              types.String `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	UserGroupIDs    types.Set    `tfsdk:"user_group_ids"`
	UserIDs         types.Set    `tfsdk:"user_ids"`
	HostGroupIDs    types.Set    `tfsdk:"host_group_ids"`
	TriggerNameLike types.Set    `tfsdk:"trigger_name_like"`
	Subject         types.String `tfsdk:"subject"`
	Message         types.String `tfsdk:"message"`
	Enabled         types.Bool   `tfsdk:"enabled"`
	EscPeriod       types.String `tfsdk:"esc_period"`
}

func NewActionResource() resource.Resource {
	return &actionResource{}
}

func (r *actionResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_action"
}

func (r *actionResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Zabbix trigger action: send notifications (e.g. email) when a trigger fires (problem).",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Action name (e.g. \"Envoyer mail en cas de problème\").",
			},
			"user_group_ids": schema.SetAttribute{
				Required:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "IDs of user groups to notify (e.g. Zabbix administrators). Use data source or variable.",
			},
			"user_ids": schema.SetAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "Optional: IDs of specific users to notify in addition to user groups (e.g. fst-audiovisuel).",
			},
			"host_group_ids": schema.SetAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "If set, action runs only when the trigger's host belongs to one of these host groups (e.g. Videoprojecteur Lampe, Videoprojecteur Laser).",
			},
			"trigger_name_like": schema.SetAttribute{
				Optional:            true,
				ElementType:         types.StringType,
				MarkdownDescription: "If set, action runs only when trigger name (description) contains any of these strings (e.g. [\"Lampe\", \"Laser\"] for Videoprojecteur Lampe/Laser).",
			},
			"subject": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Email subject. Supports macros: {TRIGGER.NAME}, {HOST.NAME}, {EVENT.STATUS}, etc.",
			},
			"message": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Email body. Supports Zabbix macros.",
			},
			"enabled": schema.BoolAttribute{
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(true),
				MarkdownDescription: "Whether the action is enabled.",
			},
			"esc_period": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Default:             stringdefault.StaticString("1h"),
				MarkdownDescription: "Minimum interval between notifications (e.g. \"1h\", \"60s\").",
			},
		},
	}
}

func (r *actionResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *actionResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan actionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	groupIDs, d := setToStrings(ctx, plan.UserGroupIDs)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	userIDs, _ := setToStringsOptional(ctx, plan.UserIDs)
	hostGroupIDs, _ := setToStringsOptional(ctx, plan.HostGroupIDs)
	triggerNameLike, _ := setToStringsOptional(ctx, plan.TriggerNameLike)

	id, err := r.client.ActionCreate(ctx, zabbix.ActionCreateRequest{
		Name:            plan.Name.ValueString(),
		UserGroupIDs:    groupIDs,
		UserIDs:         userIDs,
		HostGroupIDs:    hostGroupIDs,
		TriggerNameLike: triggerNameLike,
		Subject:         plan.Subject.ValueString(),
		Message:         plan.Message.ValueString(),
		Enabled:         plan.Enabled.ValueBool(),
		EscPeriod:       plan.EscPeriod.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("action.create error", err.Error())
		return
	}

	plan.ID = types.StringValue(id)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *actionResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		// Provider configuration not known yet: keep the current state.
		return
	}
	var state actionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	action, err := r.client.ActionGetByID(ctx, state.ID.ValueString())
	if err != nil {
		if zabbix.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("action.get error", err.Error())
		return
	}

	state.Name = types.StringValue(action.Name)
	// The subject and message are those of the message operation. Actions created by older
	// versions of this provider use the media type defaults (default_msg 1): they show up as
	// the defaults below, so the next apply sets the configured text.
	subject := "Zabbix: {TRIGGER.STATUS} - {HOST.NAME}: {TRIGGER.NAME}"
	message := "Trigger: {TRIGGER.NAME}\nHost: {HOST.NAME}\nSeverity: {TRIGGER.SEVERITY}\nStatus: {TRIGGER.STATUS}\nTime: {EVENT.DATE} {EVENT.TIME}\nItem value: {ITEM.VALUE}\n"
	for _, op := range action.Operations {
		if op.Opmessage != nil && op.Opmessage.DefaultMsg == "0" {
			subject, message = op.Opmessage.Subject, op.Opmessage.Message
			break
		}
	}
	// Keep the configured spelling when only whitespace differs (heredocs, trailing newline).
	if state.Subject.IsNull() || strings.TrimSpace(state.Subject.ValueString()) != strings.TrimSpace(subject) {
		state.Subject = types.StringValue(strings.TrimSpace(subject))
	}
	if state.Message.IsNull() || normalizeActionMessage(state.Message.ValueString()) != normalizeActionMessage(message) {
		state.Message = types.StringValue(normalizeActionMessage(message))
	}
	state.Enabled = types.BoolValue(action.Status == "0")
	state.EscPeriod = types.StringValue(action.EscPeriod)

	groupIDs := make([]string, 0)
	userIDs := make([]string, 0)
	for _, op := range action.Operations {
		for _, g := range op.OpmessageGrp {
			if g.UsrgrpID != "" {
				groupIDs = append(groupIDs, g.UsrgrpID)
			}
		}
		for _, u := range op.OpmessageUsr {
			if u.UserID != "" {
				userIDs = append(userIDs, u.UserID)
			}
		}
	}
	state.UserGroupIDs, _ = types.SetValueFrom(ctx, types.StringType, groupIDs)
	state.UserIDs = optionalSetFromAPI(ctx, state.UserIDs, userIDs)

	// Rebuild host_group_ids and trigger_name_like from conditions (type 0 = host group, 3 = trigger
	// name). Other condition types (e.g. 2 = a given trigger) are not managed by this resource.
	conds := action.Conditions
	if action.Filter != nil && len(action.Filter.Conditions) > 0 {
		conds = action.Filter.Conditions
	}
	hostGroupIDs := make([]string, 0)
	triggerNameLike := make([]string, 0)
	for _, c := range conds {
		ct := string(c.ConditionType)
		switch ct {
		case "0":
			if c.Value != "" {
				hostGroupIDs = append(hostGroupIDs, c.Value)
			}
		case "3": // trigger name "contains"; type 2 is a trigger ID, not a name pattern
			if c.Value != "" {
				triggerNameLike = append(triggerNameLike, c.Value)
			}
		}
	}
	state.HostGroupIDs = optionalSetFromAPI(ctx, state.HostGroupIDs, hostGroupIDs)
	state.TriggerNameLike = optionalSetFromAPI(ctx, state.TriggerNameLike, triggerNameLike)

	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

func (r *actionResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan actionResourceModel
	var state actionResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	groupIDs, d := setToStrings(ctx, plan.UserGroupIDs)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	userIDs, _ := setToStringsOptional(ctx, plan.UserIDs)
	hostGroupIDs, _ := setToStringsOptional(ctx, plan.HostGroupIDs)
	triggerNameLike, _ := setToStringsOptional(ctx, plan.TriggerNameLike)

	err := r.client.ActionUpdate(ctx, state.ID.ValueString(), zabbix.ActionCreateRequest{
		Name:            plan.Name.ValueString(),
		UserGroupIDs:    groupIDs,
		UserIDs:         userIDs,
		HostGroupIDs:    hostGroupIDs,
		TriggerNameLike: triggerNameLike,
		Subject:         plan.Subject.ValueString(),
		Message:         plan.Message.ValueString(),
		Enabled:         plan.Enabled.ValueBool(),
		EscPeriod:       plan.EscPeriod.ValueString(),
	})
	if err != nil {
		resp.Diagnostics.AddError("action.update error", err.Error())
		return
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *actionResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state actionResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := r.client.ActionDelete(ctx, state.ID.ValueString())
	if err != nil && !zabbix.IsNotFound(err) {
		resp.Diagnostics.AddError("action.delete error", err.Error())
	}
}

func (r *actionResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("id"), req, resp)
}

// optionalSetFromAPI returns the values read from Zabbix for an optional set attribute. With no
// values it returns null, or an empty set when the attribute was configured as an empty set, so
// that `[]` in the configuration does not produce a diff.
func optionalSetFromAPI(ctx context.Context, prior types.Set, values []string) types.Set {
	if len(values) == 0 && (prior.IsNull() || prior.IsUnknown()) {
		return types.SetNull(types.StringType)
	}
	return stringSetValue(ctx, values)
}

// normalizeActionMessage rend le message canonique pour éviter la dérive avec le heredoc Terraform :
func normalizeActionMessage(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimSpace(line)
	}
	s = strings.TrimRight(strings.Join(lines, "\n"), " \t\n\r")
	if s != "" {
		s += "\n"
	}
	return s
}
