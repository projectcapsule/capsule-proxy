// Copyright 2020-2026 Project Capsule Authors
// SPDX-License-Identifier: Apache-2.0

package audit

import (
	"fmt"
	"net"
	"os"
	"strings"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/apimachinery/pkg/util/validation"
	apirequest "k8s.io/apiserver/pkg/endpoints/request"
)

const (
	getVerb          = "get"
	listVerb         = "list"
	watchVerb        = "watch"
	proxyVerb        = "proxy"
	localMode        = "local"
	outcomeCompleted = "completed"
	outcomeAborted   = "aborted"
	failed           = "failed"
	captureComplete  = "complete"
	capturePartial   = "partial"
	watchError       = "ERROR"
	tableKind        = "Table"
)

// Options are compiled once, before the server starts accepting requests.
type Options struct {
	Enabled              bool
	Verbs                []string
	ReturnedObjects      []string
	WatchReturnedObjects bool
}

type Auditor struct {
	logger          *zap.Logger
	resolver        apirequest.RequestInfoFactory
	trustedProxies  []*net.IPNet
	verbs           map[string]sets.Set[string]
	returnedObjects sets.Set[string]
	watchObjects    bool
}

func New(options Options, trustedProxies []*net.IPNet) (*Auditor, error) {
	encoder := zap.NewProductionEncoderConfig()
	encoder.TimeKey = "timestamp"
	encoder.EncodeTime = zapcore.RFC3339NanoTimeEncoder
	// A dedicated, unsampled core keeps audit events independent of --zap-log-level.
	core := zapcore.NewCore(
		zapcore.NewJSONEncoder(encoder),
		zapcore.Lock(os.Stdout),
		zap.InfoLevel,
	)

	return newAuditor(options, trustedProxies, zap.New(core).Named("audit"))
}

func newAuditor(options Options, trustedProxies []*net.IPNet, logger *zap.Logger) (*Auditor, error) {
	a := &Auditor{
		logger: logger,
		resolver: apirequest.RequestInfoFactory{
			APIPrefixes:          sets.NewString("api", "apis"),
			GrouplessAPIPrefixes: sets.NewString("api"),
		},
		trustedProxies:  trustedProxies,
		verbs:           make(map[string]sets.Set[string]),
		returnedObjects: sets.New[string](),
		watchObjects:    options.WatchReturnedObjects,
	}

	allowed := sets.New(
		getVerb, listVerb, watchVerb,
		"create", "update", "patch", "delete", "deletecollection",
		proxyVerb,
	)

	for _, rule := range options.Verbs {
		resource, value, ok := strings.Cut(rule, "=")
		if !ok || (resource != "*" && !validResource(resource)) {
			return nil, fmt.Errorf("invalid --audit-verbs rule %q, expected resource[.group]=verb[,verb...]", rule)
		}

		if _, exists := a.verbs[resource]; exists {
			return nil, fmt.Errorf("duplicate --audit-verbs rule for %q", resource)
		}

		verbs := sets.New(strings.Split(value, ",")...)
		if value != "*" && !allowed.IsSuperset(verbs) {
			return nil, fmt.Errorf("invalid audit verbs for %q: %q", resource, value)
		}

		a.verbs[resource] = verbs
	}

	for _, resource := range options.ReturnedObjects {
		if !validResource(resource) {
			return nil, fmt.Errorf("invalid --audit-returned-object %q, expected resource[.group]", resource)
		}

		a.returnedObjects.Insert(resource)
	}

	if !options.Enabled {
		return nil, nil
	}

	return a, nil
}

func validResource(key string) bool {
	resource, group, grouped := strings.Cut(key, ".")

	return len(validation.IsDNS1035Label(resource)) == 0 && (!grouped || len(validation.IsDNS1123Subdomain(group)) == 0)
}

func (a *Auditor) includes(key, verb string) bool {
	verbs, ok := a.verbs[key]
	if !ok {
		verbs = a.verbs["*"]
	}

	return verbs == nil || verbs.Has("*") || verbs.Has(verb)
}
