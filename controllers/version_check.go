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

package controllers

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	"github.com/projectsveltos/libsveltos/lib/k8s_utils"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
	"github.com/projectsveltos/sveltos-agent/pkg/evaluation"
)

// StartVersionPoller re-evaluates, through evaluator, the Classifiers using the Kubernetes version
// when the version of the cluster changes. evaluator, when nil, is the process-wide manager.
func StartVersionPoller(ctx context.Context, remoteRestConfig *rest.Config,
	localClient client.Client, evaluator evaluation.Evaluator, logger logr.Logger) {

	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()

	var lastVersion string

	// Run once at startup
	check := func() {
		version, err := k8s_utils.GetKubernetesVersion(ctx, remoteRestConfig, logger)
		if err != nil {
			logger.V(logs.LogInfo).Error(err, "failed to get kubernetes version")
			return
		}

		if lastVersion != "" && version != lastVersion {
			logger.V(logs.LogInfo).Info("Kubernetes version change detected", "old", lastVersion, "new", version)
			err = revaluateClassifiers(ctx, localClient, evaluator, logger)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "failed to evaluate classifiers")
				return
			}
		}
		lastVersion = version
	}

	logger.V(logs.LogInfo).Info("starting version poller")
	check() // Initial check

	for {
		select {
		case <-ticker.C:
			check()
		case <-ctx.Done():
			logger.V(logs.LogInfo).Info("closing version poller")
			return
		}
	}
}

func revaluateClassifiers(ctx context.Context, remoteClient client.Client, evaluator evaluation.Evaluator,
	logger logr.Logger) error {

	// Re-evaluate all Classifiers using Kubernetes as one of the criteria
	list, err := findClassifierUsingKubernetesVersion(ctx, remoteClient, logger)
	if err != nil {
		logger.V(logs.LogInfo).Error(err, "failed to find classifier using kubernetes version")
		return err
	}

	manager := getEvaluator(evaluator)
	for i := range list {
		logger.V(logs.LogDebug).Info(fmt.Sprintf("classifier %s needs re-evaluation", list[i]))
		manager.EvaluateClassifier(list[i])
	}

	return nil
}

func findClassifierUsingKubernetesVersion(ctx context.Context,
	localClient client.Client, logger logr.Logger) ([]string, error) {

	classifierList := &libsveltosv1beta1.ClassifierList{}
	err := localClient.List(ctx, classifierList)
	if err != nil {
		return nil, err
	}

	result := make([]string, 0)

	for i := range classifierList.Items {
		classifier := &classifierList.Items[i]
		if len(classifier.Spec.KubernetesVersionConstraints) > 0 {
			result = append(result, classifier.Name)
		}
	}

	return result, nil
}
