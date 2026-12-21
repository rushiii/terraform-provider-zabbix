package provider

import (
	"context"

	"github.com/rushiii/terraform-provider-zabbix/internal/zabbix"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSource              = &templateGroupDataSource{}
	_ datasource.DataSourceWithConfigure = &templateGroupDataSource{}
)

// templateGroupDataSource looks up an existing template group by name, e.g. "Templates".
type templateGroupDataSource struct {
	client *zabbix.Client
}

type templateGroupDataSourceModel struct {
	ID   types.String `tfsdk:"id"`
	Name types.String `tfsdk:"name"`
}

func NewTemplateGroupDataSource() datasource.DataSource {
	return &templateGroupDataSource{}
}

func (d *templateGroupDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_template_group"
}

func (d *templateGroupDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Looks up an existing template group by name (Zabbix 6.2+), e.g. the built-in \"Templates\".",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Exact name of the template group.",
			},
			"id": schema.StringAttribute{
				Computed:            true,
				MarkdownDescription: "Template group ID.",
			},
		},
	}
}

func (d *templateGroupDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	providerData, ok := req.ProviderData.(*providerData)
	if !ok || providerData.Client == nil {
		resp.Diagnostics.AddError("Invalid provider", "Zabbix client unavailable.")
		return
	}
	d.client = providerData.Client
}

func (d *templateGroupDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var config templateGroupDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &config)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if d.client == nil {
		resp.Diagnostics.AddError("Provider not configured", providerNotConfigured)
		return
	}
	group, err := d.client.TemplateGroupGetByName(ctx, config.Name.ValueString())
	if err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("name"), "Template group not found", err.Error())
		return
	}
	config.ID = types.StringValue(group.GroupID)
	resp.Diagnostics.Append(resp.State.Set(ctx, &config)...)
}
