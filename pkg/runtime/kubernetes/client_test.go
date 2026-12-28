package kubernetes

import (
	"context"
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/flowcontrol"
)

func TestClientsShareKubernetesRequestBudget(t *testing.T) {
	cfg := &rest.Config{Host: "http://127.0.0.1"}
	client, err := fromRest(cfg)
	if err != nil {
		t.Fatal(err)
	}
	limiter := client.Config.RateLimiter
	if limiter == nil || client.Clientset.CoreV1().RESTClient().GetRateLimiter() != limiter ||
		client.Clientset.Discovery().RESTClient().GetRateLimiter() != limiter {
		t.Fatal("typed and discovery clients must share the initialized budget")
	}
	blocked := errors.New("request budget exhausted")
	cfg.RateLimiter = &blockedLimiter{RateLimiter: flowcontrol.NewFakeAlwaysRateLimiter(), err: blocked}
	client, err = fromRest(cfg)
	if err != nil {
		t.Fatal(err)
	}
	pods := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	if _, err := client.Dynamic.Resource(pods).List(t.Context(), metav1.ListOptions{}); !errors.Is(err, blocked) {
		t.Fatalf("dynamic client bypassed the shared limiter: %v", err)
	}
}

type blockedLimiter struct {
	flowcontrol.RateLimiter
	err error
}

func (l *blockedLimiter) Wait(context.Context) error { return l.err }
