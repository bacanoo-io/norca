# Written by rigger stack sync: the versions of the modules of the stack and
# where they were found. Kept in version control; not edited.

module "example/nats" {
  version    = "1.0.0"
  constraint = "~> 1.0"
  repository = "github.com/example/rigger-registry"
  path       = "modules/nats"
  ref        = "nats/v1.0.0"
  commit     = "6cee6b6eb0b89e4efbd582f57739e273db00f283"
  digest     = "sha256:2e519c1c6cd614a4e817a60124cc84877d141e7a879e756a70fcedc5d80e653f"
}

module "example/postgres" {
  version    = "0.3.0"
  constraint = "~> 0.3"
  repository = "github.com/example/rigger-registry"
  path       = "modules/postgres"
  ref        = "postgres/v0.3.0"
  commit     = "6cee6b6eb0b89e4efbd582f57739e273db00f283"
  digest     = "sha256:488f98cb0898ef9fc79d08ec7ad5be5bee88567b45546ff983508fafadb4b9c7"
}
