---
page_title: "zabbix_template_group Resource"
subcategory: ""
description: |-
  Manages a Zabbix template group (Zabbix 6.2+).
---

# zabbix_template_group (Resource)

Manages a template group. Since Zabbix 6.2, templates are put in template groups, separate
from host groups: `zabbix_template.host_group_ids` takes template group IDs.

## Example Usage

```terraform
resource "zabbix_template_group" "custom" {
  name = "Templates/Custom"
}

resource "zabbix_template" "switch" {
  host           = "tpl-switch-snmp"
  host_group_ids = [zabbix_template_group.custom.id]
}
```

## Schema

### Required

- `name` (String) Name of the template group.

### Read-Only

- `id` (String) Template group ID.

## Notes

- Requires Zabbix 6.2 or later; before 6.2, templates are put in host groups (`zabbix_host_group`).

## Import

```bash
tofu import zabbix_template_group.custom 15
```
