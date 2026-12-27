# CI (unit testing)

`test-core.json` puts every package of the norca module that has tests into a
group. `make test` and `make test-nomad` run the groups named in
`GOTEST_GROUP`, by default all of them:

```shell
make test GOTEST_GROUP="quick client"
```

`tools/missing` translates the groups into packages. A name that is not a
group ends the run with an error.

A package that is in no group fails `make missing`, which the vet job of
`.github/workflows/test.yml` runs. Add a new package to `quick`, unless its
tests take minutes.

The unit job of `.github/workflows/test.yml` has a list of its own: the
packages whose tests need neither root nor Docker, Consul or Vault, and that
end within about two minutes. Add a new package there too if that is true
for it. The other tests run only locally.
