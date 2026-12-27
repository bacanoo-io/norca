// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: MPL-2.0

package stream

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shoenig/test/must"

	"github.com/bacanoo-io/norca/norca/acl"
	"github.com/bacanoo-io/norca/norca/ci"
	"github.com/bacanoo-io/norca/norca/norca/structs"
)

// namespacedTopics are the topics whose events lie in a namespace, with what an
// event of them needs beside it. A token sees the events of the namespaces that
// it may read.
var namespacedTopics = map[structs.Topic]structs.Event{
	structs.TopicDeployment:       {},
	structs.TopicEvaluation:       {},
	structs.TopicAllocation:       {},
	structs.TopicJob:              {},
	structs.TopicService:          {},
	structs.TopicVariables:        {},
	structs.TopicCSIVolume:        {},
	structs.TopicNamespace:        {},
	structs.TopicServiceIntention: {},
	structs.TopicScaling:          {},
	structs.TopicSecret:           {},
	structs.TopicRiggerStack:      {},
	structs.TopicNetworkPolicy:    {Payload: &structs.NetworkPolicyEvent{}},
	structs.TopicCustomObject:     {FilterKeys: []string{"db.example.com/PostgresCluster"}},
	structs.TopicConsulKV:         {Payload: &structs.ConsulKVEvent{ConsulKV: &structs.ConsulKVChange{Path: "consul/kv", Key: "app"}}},
}

// regionTopics are the topics about the region, with a rule that lets a token
// see all of their events. Before a topic is added here, its events must have
// nothing that needs a right in a namespace.
var regionTopics = map[structs.Topic]string{
	structs.TopicNode:            `node { policy = "read" }`,
	structs.TopicRebalance:       `node { policy = "read" }`,
	structs.TopicQuota:           `quota { policy = "read" }`,
	structs.TopicAdmissionPolicy: `admission { policy = "read" }`,
	structs.TopicBackup:          `backup { policy = "read" }`,
	structs.TopicServer:          `operator { policy = "read" }`,
	structs.TopicSchedulerConfig: `operator { policy = "read" }`,
	structs.TopicAutopilotConfig: `operator { policy = "read" }`,
	structs.TopicMTLSLinkCA:      `operator { policy = "read" }`,
	structs.TopicSecretAccess:    `operator { policy = "read" }`,
	// The CAs are public.
	structs.TopicMTLSRoot: `namespace "default" { capabilities = ["list-jobs"] }`,
}

// managementTopics are the topics that need a management token.
var managementTopics = []structs.Topic{
	structs.TopicAll,
	structs.TopicNodePool,
	structs.TopicACLPolicy,
	structs.TopicACLToken,
	structs.TopicACLRole,
	structs.TopicACLAuthMethod,
	structs.TopicACLBindingRule,
}

// topicConstants returns the constants of the type Topic of the package
// structs, read from its source, so that none can be forgotten here.
func topicConstants(t *testing.T) []structs.Topic {
	t.Helper()
	files, err := filepath.Glob("../structs/*.go")
	must.NoError(t, err)

	var topics []structs.Topic
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || strings.HasSuffix(name, ".generated.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		must.NoError(t, err)
		for _, decl := range file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			for _, s := range gen.Specs {
				spec := s.(*ast.ValueSpec)
				if typ, ok := spec.Type.(*ast.Ident); !ok || typ.Name != "Topic" {
					continue
				}
				for _, value := range spec.Values {
					topic, err := strconv.Unquote(value.(*ast.BasicLit).Value)
					must.NoError(t, err)
					topics = append(topics, structs.Topic(topic))
				}
			}
		}
	}
	must.SliceContains(t, topics, structs.TopicJob)
	must.SliceContains(t, topics, structs.TopicRiggerStack)
	return topics
}

// Whatever a token subscribed to, and "*" as the namespace needs a right in one
// namespace only, it gets the events that it may see. This goes over all topics
// of the source, so a new one needs a decision.
func TestAuthorizeEvents_AllTopics(t *testing.T) {
	ci.Parallel(t)

	const all = `{
  policy = "write"
  capabilities = ["read-secret-engine"]
  variables { path "*" { capabilities = ["read", "list"] } }
  secret "*" { capabilities = ["list-secrets"] }
  object "db.example.com/*" { policy = "read" }
  object "rigger.norca.io/*" { policy = "read" }
}`
	const none = `{
  policy = "deny"
  variables { path "*" { capabilities = ["deny"] } }
  secret "*" { capabilities = ["deny"] }
  object "db.example.com/*" { policy = "deny" }
  object "rigger.norca.io/*" { policy = "deny" }
}`
	const region = `
node { policy = "write" }
operator { policy = "write" }
quota { policy = "write" }
admission { policy = "write" }
backup { policy = "write" }
`
	one := compileTestACL(t, `namespace "mine" `+all+region)
	allButOne := compileTestACL(t, `namespace "*" `+all+` namespace "other" `+none+region)
	everything := compileTestACL(t, `namespace "*" `+all+region)
	management, err := acl.NewACL(true, nil)
	must.NoError(t, err)

	for _, topic := range topicConstants(t) {
		t.Run(string(topic), func(t *testing.T) {
			event := func(namespace string) structs.Event {
				ev := namespacedTopics[topic]
				ev.Topic, ev.Namespace, ev.Key = topic, namespace, "app"
				return ev
			}
			subscription := &SubscribeRequest{Namespace: structs.AllNamespacesSentinel,
				Topics: map[structs.Topic][]string{topic: {"*"}}}
			mine, other := event("mine"), event("other")
			events := []structs.Event{mine, other}
			must.Eq(t, events, authorizeEvents(management, events))
			must.True(t, aclAllowsSubscription(management, subscription))
			must.True(t, aclAllowsSubscription(nil, subscription) || topic == structs.TopicAll)

			kinds := 0
			if _, ok := namespacedTopics[topic]; ok {
				kinds++
				must.Eq(t, []structs.Event{mine}, authorizeEvents(one, events))
				must.Eq(t, []structs.Event{mine}, authorizeEvents(allButOne, events))
				must.Eq(t, events, authorizeEvents(everything, events))
			}
			if rule, ok := regionTopics[topic]; ok {
				kinds++
				reader := compileTestACL(t, rule)
				must.True(t, aclAllowsSubscription(reader, subscription))
				must.Eq(t, events, authorizeEvents(reader, events))
				if topic != structs.TopicMTLSRoot {
					noRule := compileTestACL(t, `namespace "*" `+all)
					must.False(t, aclAllowsSubscription(noRule, subscription))
					must.SliceEmpty(t, authorizeEvents(noRule, events))
				}
			}
			for _, m := range managementTopics {
				if m == topic {
					kinds++
					must.False(t, aclAllowsSubscription(everything, subscription))
					must.SliceEmpty(t, authorizeEvents(everything, events))
				}
			}
			must.Eq(t, 1, kinds, must.Sprintf("put the topic %s in one of the lists of this test: "+
				"it says who may see an event of it", topic))
		})
	}
}

// A subscription to all namespaces gets the events of the namespaces that its
// token may read, without those a deny rule covers.
func TestEventBroker_AllNamespaces(t *testing.T) {
	ci.Parallel(t)

	readJob := func(namespace string) string {
		return `namespace "` + namespace + `" { capabilities = ["read-job"] }` + "\n"
	}
	resolver := &testResolver{rules: readJob("*") + `namespace "secret" { policy = "deny" }`}
	broker, err := NewEventBroker(t.Context(), nil, EventBrokerCfg{})
	must.NoError(t, err)
	topics := map[structs.Topic][]string{}
	for _, topic := range []structs.Topic{structs.TopicJob, structs.TopicEvaluation, structs.TopicAllocation,
		structs.TopicDeployment, structs.TopicService} {
		topics[topic] = []string{"*"}
	}
	sub, _, err := broker.SubscribeWithACLCheck(&SubscribeRequest{Token: "workload-identity",
		Namespace: structs.AllNamespacesSentinel, Topics: topics, ResolveACL: resolver.resolve})
	must.NoError(t, err)
	defer sub.Unsubscribe()

	publish := func(index uint64) {
		events := &structs.Events{Index: index}
		for topic := range topics {
			for _, namespace := range []string{"default", "secret", "prod"} {
				events.Events = append(events.Events, structs.Event{Topic: topic, Namespace: namespace, Index: index})
			}
		}
		broker.Publish(events)
	}
	namespaces := func() map[string]int {
		got, err := sub.Next(t.Context())
		must.NoError(t, err)
		seen := map[string]int{}
		for _, ev := range got.Events {
			seen[ev.Namespace]++
		}
		return seen
	}
	publish(1)
	must.Eq(t, map[string]int{"default": 5, "prod": 5}, namespaces())
}
