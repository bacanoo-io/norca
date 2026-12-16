# The stack "platform" of region eu: a database and a message bus from a
# registry, and the shop's own modules from this directory, wired together.
#
#   rigger stack sync    resolve versions, verify, write rigger.lock.hcl
#   norca rigger stack plan    what would change
#   norca rigger stack apply   make it so, in the order of the dependencies

rigger {
  required_version = ">= 0.1.0"
  name             = "platform" # recorded in every release as its owner
  region           = "eu"
  namespace        = "shop" # default namespace of the releases

  registry "example" {
    source = "github.com/example/rigger-registry"
  }

  # Modules of the registry must be signed with this key. The stack's own
  # modules in ./modules are part of this repository and need no signature.
  trust {
    registry          = "example"
    require_signature = true
    public_keys       = [file("keys/example-registry.pub")]
  }
}

# ---------------------------------------------------------------------------
# From the registry
# ---------------------------------------------------------------------------

module "postgres" {
  source  = "example/postgres"
  version = "~> 0.3"

  values = {
    node = var.node

    databases = [
      { name = "shop", extensions = ["pgcrypto"] },
      { name = "reports", owner = "reporting" },
    ]
  }

  atomic  = true
  timeout = "10m"
}

module "nats" {
  source  = "example/nats"
  version = "~> 1.0"

  values = {
    count = 3

    users = [
      {
        name            = "shop"
        publish_allow   = ["shop.>", "$JS.API.>"]
        subscribe_allow = ["shop.>", "_INBOX.>"]
      },
      {
        name            = "audit"
        account         = "AUDIT"
        subscribe_allow = ["norca.>", "_INBOX.>"]
        publish_allow   = ["$JS.norca-eu.API.CONSUMER.>", "$JS.ACK.>"]
      },
    ]

    # The changes of the region, when the servers listen for leaf nodes.
    norca_bus = length(var.bus_servers) == 0 ? null : {
      servers = var.bus_servers
      account = "AUDIT"
    }
  }
}

# ---------------------------------------------------------------------------
# From the global registry (an idea of the design, section 12.8: not built)
# ---------------------------------------------------------------------------

# The base of audit is to be a module of the global registry, norca/audit,
# versioned, signed and locked as any module (rigger has no built-in
# modules). Run by the standalone rigger it gets the changes through a leaf
# node (AUDIT.md); once rigger is embedded in the Norca servers it sits on
# the internal bus. What is audited is to be declared in a resource file of
# a module (<name>.audit.hcl, AUDIT.md), which this stack does not carry
# yet: the servers have no kind audit, and rigger refuses a resource of a
# kind its host cannot apply. Subjects, streams, consumers and tokens are
# the business of this module.
#
# The global registry has no such module yet, and a stack that names a
# module no registry lists is refused, so the block is a comment here. When
# the module is published, the stack imports it like its other modules:
#
#   module "audit" {
#     source  = "norca/audit"
#     version = "~> 0.1"
#   }

# ---------------------------------------------------------------------------
# The stack's own modules
# ---------------------------------------------------------------------------

# The API: installed after the database and the bus are ready, because it
# takes their outputs.
module "shop-api" {
  source = "./modules/shop-api"

  values = {
    count    = var.api_count
    database = module.postgres.databases["shop"]
    bus = {
      service = module.nats.service
      port    = module.nats.client_port
      user    = "shop"
      secret  = "nats/users/shop"
    }

    # The servers of the bus as a service reference: the API waits for two
    # healthy ones before it starts.
    # (Built here, so the plan does not check it: only a reference a module
    # gives in an output is checked.)
    nats_servers = service_ref(module.nats.service, { min = 2 })
  }
}

# The worker reads the orders the API publishes and writes the reports.
module "shop-worker" {
  source = "./modules/shop-worker"

  values = {
    database = module.postgres.databases["reports"]
    bus      = module.shop-api.bus # the same connection the API uses
    subjects = module.shop-api.order_subjects
  }
}
