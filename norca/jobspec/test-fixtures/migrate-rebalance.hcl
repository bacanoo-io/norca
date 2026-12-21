# SPDX-FileCopyrightText: 2026 Norca contributors
# SPDX-License-Identifier: MPL-2.0

job "foo" {
  datacenters = ["dc1"]
  type        = "service"

  migrate {
    rebalance = true
  }

  group "api" {
    migrate {
      rebalance_scope = "datacenter"
    }

    task "api" {
      driver = "raw_exec"

      config {
        command = "bash"
      }
    }
  }

  group "cache" {
    migrate {
      rebalance = false
    }

    task "cache" {
      driver = "raw_exec"

      config {
        command = "bash"
      }
    }
  }
}
