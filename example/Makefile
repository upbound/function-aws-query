# Render every function-aws-query example against a locally running instance of
# the function, using `crossplane render`.
#
#   make render        # build+start the function, render every example, report PASS/FAIL, stop
#   make commands      # print the copy-pasteable render commands (for manual inspection)
#   make serve         # run the function in the foreground (for manual `crossplane render`)
#   make render-irsa   # render the IRSA example (needs real IRSA/role; excluded from `render`)
#   make render-assume-role ROLE_ARN=arn:aws:iam::<acct>:role/<name>
#                      # render the assumeRoleChainRef example (needs a role your creds can assume)
#   make render-kms-key KEY_ID=alias/<name>
#                      # render the DescribeKey example (needs a key your creds can describe)
#   make clean
#
# Requires: go, the crossplane CLI, and working AWS credentials in
# secrets/aws-creds.yaml (the committed file is a placeholder).

SHELL := /bin/bash
.ONESHELL:
.DEFAULT_GOAL := render

ROOT  := ..
BIN   ?= /tmp/function-aws-query-render
ADDR  ?= localhost:9443
PORT  := $(lastword $(subst :, ,$(ADDR)))
CREDS := secrets/aws-creds.yaml
FUNCS := functions.yaml

# Context payload for the context-sourced dynamic example.
CTX := awsQuery={"region":"eu-central-1","imageParams":{"owners":"099720109477"},"imageFilters":[{"name":"name","values":["ubuntu/images/hvm-ssd/ubuntu-jammy-22.04-amd64-server-*"]}]}

# Single source of truth: name|xr|composition|extra-args. Both `render` and
# `commands` iterate over this, so the executed and printed commands never drift.
# Every example renders with -rc: -r (function results) + -c (context), so the
# context-target examples show their result and the rest are unaffected.
define EXAMPLES
regions|xr.yaml|composition.yaml|
caller-identity|xr.yaml|composition-caller-identity.yaml|
availability-zones|xr.yaml|composition-availability-zones.yaml|
ami-lookup|xr.yaml|composition-ami-lookup.yaml|
service-quotas|xr.yaml|composition-service-quotas.yaml|
cloudcontrol-vpcs|xr.yaml|composition-cloudcontrol-vpcs.yaml|
cloudcontrol-ids|xr.yaml|composition-cloudcontrol-ids.yaml|
tagging-subnets|xr.yaml|composition-tagging-subnets.yaml|
ec2-route-tables|xr.yaml|composition-ec2-route-tables.yaml|
ec2-subnets|xr.yaml|composition-ec2-subnets.yaml|
ec2-security-groups|xr.yaml|composition-ec2-security-groups.yaml|
ec2-security-group-rules|xr.yaml|composition-ec2-security-group-rules.yaml|
acm-certificates|xr.yaml|composition-acm-certificates.yaml|
dynamic-refs|xr-dynamic.yaml|composition-dynamic-refs.yaml|
dynamic-context|xr.yaml|composition-dynamic-context.yaml|--context-values='$(CTX)'
endef
export EXAMPLES

.PHONY: render commands serve render-irsa render-assume-role render-kms-key build clean help

build: $(BIN)

$(BIN): $(wildcard $(ROOT)/*.go) $(wildcard $(ROOT)/input/v1beta1/*.go)
	@echo ">> building function"
	cd $(ROOT) && go build -o $(BIN) .

serve: build
	@echo ">> serving on $(ADDR) (Ctrl-C to stop)"
	$(BIN) --insecure --debug --address=$(ADDR)

# Print the render commands for manual copy-paste. Start the function first
# (`make serve` in another terminal); these connect to it via the Development
# runtime. Add `-o yaml` or pipe to `yq`/`less` to inspect the full output.
commands:
	@echo "# Start the function first (another terminal):  make serve"
	@echo "# Then run any of these from the example/ directory:"
	@echo
	@while IFS='|' read -r name xr comp extra; do \
	  [ -z "$$name" ] && continue; \
	  echo "# $$name"; \
	  echo "crossplane render $$xr $$comp $(FUNCS) --function-credentials=$(CREDS) $$extra -rc"; \
	  echo; \
	done <<< "$$EXAMPLES"
	@echo "# irsa (needs real IRSA/Pod Identity + a valid assumeRoleChain role)"
	@echo "crossplane render xr.yaml composition-irsa.yaml $(FUNCS) -rc"
	@echo
	@echo "# assume-role-chain-ref (needs a role your credentials can assume)"
	@echo "crossplane render xr.yaml composition-assume-role-chain-ref.yaml $(FUNCS) --function-credentials=$(CREDS) --context-values='$$ROLE_CTX' -rc"
	@echo
	@echo "# kms-key (needs a key or alias your credentials can describe)"
	@echo "$(KMS_SED) composition-kms-key.yaml > $(KMS_COMP) && crossplane render xr.yaml $(KMS_COMP) $(FUNCS) --function-credentials=$(CREDS) -rc"

render: build
	@set -uo pipefail
	creds=$$(grep 'credentials:' $(CREDS) | awk '{print $$2}' | base64 -d 2>/dev/null)
	if printf '%s' "$$creds" | grep -q REPLACE_WITH; then
	  echo "secrets/aws-creds.yaml is a placeholder — put real AWS credentials there first."
	  echo "(it is skip-worktree'd, so your changes stay out of git)"
	  exit 2
	fi
	$(BIN) --insecure --address=$(ADDR) >/tmp/fn-render.log 2>&1 &
	FN_PID=$$!
	trap 'kill $$FN_PID 2>/dev/null || true' EXIT
	for i in $$(seq 1 40); do (exec 3<>/dev/tcp/127.0.0.1/$(PORT)) 2>/dev/null && break; sleep 0.25; done
	fail=0
	while IFS='|' read -r name xr comp extra; do
	  [ -z "$$name" ] && continue
	  if eval "crossplane render $$xr $$comp $(FUNCS) --function-credentials=$(CREDS) $$extra -rc" >/tmp/render-$$name.out 2>&1; then
	    echo "PASS  $$name"
	  else
	    echo "FAIL  $$name"; tail -2 /tmp/render-$$name.out | sed 's/^/      /'; fail=1
	  fi
	done <<< "$$EXAMPLES"
	echo
	if [ $$fail -ne 0 ]; then echo "Some examples failed (see /tmp/render-*.out)"; exit 1; fi
	echo "All examples rendered successfully."

# The IRSA example uses identity.source: IRSA with a placeholder assumeRoleChain,
# so it only succeeds with real IRSA/Pod Identity and a valid role. Excluded from
# `render`; run explicitly to exercise the auth path.
render-irsa: build
	@echo ">> IRSA example: needs real IRSA/Pod Identity + a valid assumeRoleChain role"
	$(BIN) --insecure --address=$(ADDR) >/tmp/fn-render.log 2>&1 &
	FN_PID=$$!
	trap 'kill $$FN_PID 2>/dev/null || true' EXIT
	for i in $$(seq 1 40); do (exec 3<>/dev/tcp/127.0.0.1/$(PORT)) 2>/dev/null && break; sleep 0.25; done
	crossplane render xr.yaml composition-irsa.yaml $(FUNCS) -rc

# The assumeRoleChainRef example takes its chain from the environment context,
# which a real control plane fills from an EnvironmentConfig. The role must be
# assumable by the credentials in $(CREDS), so it is excluded from `render`.
ROLE_ARN ?= arn:aws:iam::222222222222:role/crossplane-readonly
ROLE_CTX := apiextensions.crossplane.io/environment={"awsQuery":{"roleChain":[{"roleARN":"$(ROLE_ARN)"}]}}
export ROLE_CTX

render-assume-role: build
	@echo ">> assumeRoleChainRef example: assuming $(ROLE_ARN)"
	$(BIN) --insecure --address=$(ADDR) >/tmp/fn-render.log 2>&1 &
	FN_PID=$$!
	trap 'kill $$FN_PID 2>/dev/null || true' EXIT
	for i in $$(seq 1 40); do (exec 3<>/dev/tcp/127.0.0.1/$(PORT)) 2>/dev/null && break; sleep 0.25; done
	crossplane render xr.yaml composition-assume-role-chain-ref.yaml $(FUNCS) --function-credentials=$(CREDS) --context-values='$(ROLE_CTX)' -rc

# DescribeKey fails on an alias that doesn't exist in the account (the list
# queries return [] instead), so the KMS example is excluded from `render`. This
# renders a copy of it with keyId set to KEY_ID.
KEY_ID   ?= alias/platform/eks
KMS_COMP := /tmp/composition-kms-key.yaml
KMS_SED  := sed 's|^\( *keyId:\).*|\1 $(KEY_ID)|'

render-kms-key: build
	@echo ">> DescribeKey example: describing $(KEY_ID)"
	$(KMS_SED) composition-kms-key.yaml > $(KMS_COMP)
	$(BIN) --insecure --address=$(ADDR) >/tmp/fn-render.log 2>&1 &
	FN_PID=$$!
	trap 'kill $$FN_PID 2>/dev/null || true' EXIT
	for i in $$(seq 1 40); do (exec 3<>/dev/tcp/127.0.0.1/$(PORT)) 2>/dev/null && break; sleep 0.25; done
	crossplane render xr.yaml $(KMS_COMP) $(FUNCS) --function-credentials=$(CREDS) -rc

clean:
	rm -f $(BIN) $(KMS_COMP) /tmp/render-*.out /tmp/fn-render.log

help:
	@echo "targets:"
	@echo "  render       build+start the function, render every example, report PASS/FAIL (default)"
	@echo "  commands     print the copy-pasteable render commands for manual inspection"
	@echo "  serve        run the function in the foreground for manual 'crossplane render'"
	@echo "  render-irsa  render the IRSA example (needs real IRSA/role)"
	@echo "  render-assume-role ROLE_ARN=...  render the assumeRoleChainRef example"
	@echo "  render-kms-key KEY_ID=alias/...  render the DescribeKey example"
	@echo "  build        build the function binary ($(BIN))"
	@echo "  clean        remove the built binary and render logs"
