# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# The quota of the apps namespace in eu-2. Every region is its own
# cluster and keeps the limit of its own region only: a limit of another
# region is refused. eu-1 has its own file (quota-apps-eu-1.hcl).
#   eu2 quota apply quota-apps-eu-2.hcl
name        = "apps"
description = "Resources of the example applications in eu-2"

limit {
  region = "eu-2"

  region_limit {
    cpu    = 2000
    memory = 2048
  }

  allocations = 15
}

task_defaults {
  cpu    = 100
  memory = 128
}

task_max {
  cpu    = 1000
  memory = 1024
}

enforce = "schedule"
