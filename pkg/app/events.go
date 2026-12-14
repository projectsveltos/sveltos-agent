/*
Copyright 2026. projectsveltos.io. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package app

import (
	"context"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const (
	eventRecorderName = "event-recorder"
)

// getEventRecorder returns the recorder sveltos-agent uses to raise Events on the resources it evaluates.
//
// An Event must live in the cluster of the resource it is about, since kubectl describe finds it there.
// Those resources always live in the cluster remoteRestConfig points to. When sveltos-agent runs in the
// managed cluster that is the cluster of the manager, so its own recorder is used. When it runs in the
// management cluster (agentless mode) the manager's recorder would write the Event to the management
// cluster, in a namespace that does not exist there, so a recorder for the managed cluster is built.
func getEventRecorder(ctx context.Context, mgr manager.Manager, remoteRestConfig *rest.Config,
	scheme *runtime.Scheme, isInMgmtCluster bool) (events.EventRecorder, error) {

	if !isInMgmtCluster {
		return mgr.GetEventRecorder(eventRecorderName), nil
	}

	return newRemoteEventRecorder(ctx, remoteRestConfig, scheme)
}

// newRemoteEventRecorder returns a recorder writing Events to the cluster remoteRestConfig points to.
// Recording stops when ctx is done.
func newRemoteEventRecorder(ctx context.Context, remoteRestConfig *rest.Config, scheme *runtime.Scheme,
) (events.EventRecorder, error) {

	clientset, err := kubernetes.NewForConfig(remoteRestConfig)
	if err != nil {
		return nil, err
	}

	return newEventRecorder(ctx, clientset, scheme)
}

func newEventRecorder(ctx context.Context, clientset kubernetes.Interface, scheme *runtime.Scheme,
) (events.EventRecorder, error) {

	broadcaster := events.NewBroadcaster(&events.EventSinkImpl{Interface: clientset.EventsV1()})
	if err := broadcaster.StartRecordingToSinkWithContext(ctx); err != nil {
		return nil, err
	}

	// Stopping the recording does not release the broadcaster. A worker of a group is started again when
	// its token expires, so without this each restart would leave a broadcaster behind.
	go func() {
		<-ctx.Done()
		broadcaster.Shutdown()
	}()

	return broadcaster.NewRecorder(scheme, eventRecorderName), nil
}
