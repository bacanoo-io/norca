# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

# The quota of the apps namespace in eu-1. Every region is its own
# cluster and keeps the limit of its own region only: a limit of another
# region is refused. eu-2 has its own file (quota-apps-eu-2.hcl).
#   eu1 quota apply quota-apps-eu-1.hcl
name        = "apps"
description = "Resources of the example applications in eu-1"

limit {
  region = "eu-1"

  region_limit {
    cpu    = 4000
    memory = 4096
  }

  allocations = 30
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
