---
page_title: "zabbix_template_group Data Source"
subcategory: ""
description: |-
  Looks up an existing template group by name (Zabbix 6.2+).
---

# zabbix_template_group (Data Source)

Looks up an existing template group, e.g. the built-in "Templates", instead of writing its ID.

## Example Usage

```terraform
data "zabbix_template_group" "templates" {
  name = "Templates"
}

resource "zabbix_template" "custom" {
  host           = "tpl-custom"
  host_group_ids = [data.zabbix_template_group.templates.id]
}
```

## Schema

### Required

- `name` (String) Exact name of the template group.

### Read-Only

- `id` (String) Template group ID.
