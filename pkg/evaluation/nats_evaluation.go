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

package evaluation

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/cloudevents/sdk-go/v2/event"
	"github.com/go-logr/logr"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	libsveltosv1beta1 "github.com/projectsveltos/libsveltos/api/v1beta1"
	logs "github.com/projectsveltos/libsveltos/lib/logsettings"
)

type messagingUser struct {
	User     string `json:"user"`
	Password string `json:"password"`
}

type clientCert struct {
	CertPem []byte `json:"certPem"`
	KeyPem  []byte `json:"keyPem"`
}

type messagingAuthorization struct {
	User       *messagingUser `json:"user,omitempty"`
	Token      *string        `json:"token,omitempty"`
	ClientCert *clientCert    `json:"clientCert,omitempty"`
	RootCA     []byte         `json:"rootCA,omitempty"`
}

type configuration struct {
	URL           string                 `json:"url"`
	Subjects      []string               `json:"subjects"`
	Authorization messagingAuthorization `json:"authorization,omitempty"`
}

type stream struct {
	Name     string   `json:"name"`
	Subjects []string `json:"subjects"`
}

type consumerConfiguration struct {
	URL           string                 `json:"url"`
	Streams       []stream               `json:"streams"`
	Authorization messagingAuthorization `json:"authorization,omitempty"`
}

type natsConfiguration struct {
	Configuration configuration `json:"configuration"`
}

type jetstreamConfiguration struct {
	ConsumerConfiguration consumerConfiguration `json:"configuration"`
}

type messagingConfig struct {
	Nats      *natsConfiguration      `json:"nats,omitempty"`
	Jetstream *jetstreamConfiguration `json:"jetstream,omitempty"`
}

const (
	natsSecretName = "sveltos-nats" //nolint: gosec // name of the secret with NATS/JetStream configuration
	natsKey        = "sveltos-nats"
)

// listenForCloudEvents listens for CloudEvents over NATS/JetStream
func (m *manager) listenForCloudEvents(ctx context.Context) {
	// First load configuration
	configuration := m.loadMessagingConfiguration(ctx)

	// Then start a watcher. As soon as we start the watcher, if Secret
	// exists we get notified. Since Secret hash has already been saved
	// this notification will lead to no restart.
	// Do not change order. Otherwise a spurious restart might happen.
	m.startWatcherOnSecret(ctx)

	if configuration == nil {
		m.log.V(logs.LogInfo).Info("no messaging configuration")
		return
	}

	m.listenToNats(ctx, configuration.Nats)
	m.listenToJetStream(ctx, configuration.Jetstream)
}

func (m *manager) listenToNats(ctx context.Context, configuration *natsConfiguration) {
	if configuration == nil {
		m.log.V(logs.LogDebug).Info("no nats configuration")
		return
	}

	config := configuration.Configuration

	if config.URL == "" {
		m.log.V(logs.LogDebug).Info("nats URL is required")
	}

	if config.Subjects == nil {
		m.log.V(logs.LogDebug).Info("nats Subjects is required")
	}

	options, tmpFiles := m.connectOptions(config.Authorization)
	defer func() {
		for _, f := range tmpFiles {
			os.Remove(f)
		}
	}()

	var err error
	var nc *nats.Conn
	for {
		nc, err = nats.Connect(config.URL, options...)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to connect to NATS")
			if errors.Is(err, nats.ErrNoServers) {
				time.Sleep(time.Second)
				continue
			}
			return
		}
		break
	}

	m.log.V(logs.LogInfo).Info("connected to NATS")

	for i := range config.Subjects {
		subject := config.Subjects[i]
		_, err = nc.Subscribe(subject, func(msg *nats.Msg) {
			ce := event.New()

			err := ce.UnmarshalJSON(msg.Data)
			if err != nil {
				m.log.V(logs.LogInfo).Error(err, "is not a cloud event")
				return
			}

			if !m.isJSON(&ce) {
				m.log.V(logs.LogInfo).Info("cloud event data does not contain json")
				return
			}

			logger := m.log.WithValues("natsSubject", subject, "source", ce.Source(),
				"type", ce.Type(), "subject", ce.Subject())

			logger.V(logs.LogInfo).Info("received cloudEvent")

			err = m.evaluateCloudEvent(ctx, subject, &ce, logger)
			if err != nil {
				logger.V(logs.LogInfo).Error(err, "cloudEvent lost due to error")
			}
		})
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "restarting due to subscription err")
			restart()
		}
	}
}

func (m *manager) listenToJetStream(ctx context.Context, configuration *jetstreamConfiguration) {
	if configuration == nil {
		m.log.V(logs.LogDebug).Info("no jetStream configuration")
		return
	}

	config := configuration.ConsumerConfiguration

	if config.URL == "" {
		m.log.V(logs.LogDebug).Info("jetStream URL is required")
	}

	if config.Streams == nil {
		m.log.V(logs.LogDebug).Info("jetStream Stream list is required")
	}

	options, tmpFiles := m.connectOptions(config.Authorization)
	defer func() {
		for _, f := range tmpFiles {
			os.Remove(f)
		}
	}()

	var err error
	var nc *nats.Conn
	for {
		nc, err = nats.Connect(config.URL, options...)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to connect to NATS")
			if errors.Is(err, nats.ErrNoServers) {
				time.Sleep(time.Second)
				continue
			}
			return
		}
		break
	}

	// create jetstream context from nats connection
	js, err := jetstream.New(nc)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "failed to get jetstream")
		return
	}

	m.log.V(logs.LogInfo).Info("connected to JetStream")

	for i := range config.Streams {
		m.subscribeToJetStreamStream(ctx, js, config.Streams[i])
	}
}

func (m *manager) subscribeToJetStreamStream(ctx context.Context, js jetstream.JetStream, s stream) {
	jstream, err := js.Stream(ctx, s.Name)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, fmt.Sprintf("Failed to get stream: %s", s.Name))
		return
	}
	if len(s.Subjects) == 0 {
		m.log.V(logs.LogInfo).Info(fmt.Sprintf("no subjects for stream: %s", s.Name))
		return
	}
	cons, err := jstream.CreateOrUpdateConsumer(ctx, jetstream.ConsumerConfig{
		Name:           fmt.Sprintf("sveltos-agent-%s-%s", m.clusterNamespace, m.clusterName),
		Description:    "Sveltos agent consumer",
		FilterSubjects: s.Subjects,
		DeliverPolicy:  jetstream.DeliverNewPolicy,
	})
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, fmt.Sprintf("Failed to get consumer for stream: %s", s.Name))
		return
	}

	m.log.V(logs.LogInfo).Info(fmt.Sprintf("connected to NATS stream %s", s.Name))

	_, err = cons.Consume(func(msg jetstream.Msg) {
		ce := event.New()
		subject := msg.Subject()
		if err := ce.UnmarshalJSON(msg.Data()); err != nil {
			m.log.V(logs.LogInfo).Error(err, "is not a cloud event")
			return
		}

		if !m.isJSON(&ce) {
			m.log.V(logs.LogInfo).Info("cloud event data does not contain json")
			return
		}

		logger := m.log.WithValues("jetstreamStream", s.Name, "jetstreamSubject", subject,
			"source", ce.Source(), "type", ce.Type(), "subject", ce.Subject())
		logger.V(logs.LogInfo).Info("received cloudEvent")

		if err := m.evaluateCloudEvent(ctx, subject, &ce, logger); err != nil {
			if nakErr := msg.NakWithDelay(time.Second); nakErr != nil {
				logger.V(logs.LogInfo).Error(nakErr, "failed to nak")
			}
			return
		}
		_ = msg.Ack()
	})
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, "restarting due to consume err")
		restart()
	}
}

// startWatcherOnSecret starts a watcher on the Secret carrying NATS configuration; when it
// changes, sveltos-agent restarts. Scoped to m.sveltosNamespace unconditionally, not gated by
// namespaceScopingActive: the NATS Secret always lives at that one statically-known
// location (see loadMessagingConfiguration), so there's no "match anywhere" case to resolve --
// graceful adaptation, not the scoped feature.
func (m *manager) startWatcherOnSecret(ctx context.Context) {
	for {
		err := m.startWatcher(ctx, watchKey{gvk: *getSecretGVK(), namespace: m.sveltosNamespace})
		if err == nil {
			break
		}
		m.log.V(logs.LogInfo).Error(err, "failed to start watcher on Secrets")
		time.Sleep(time.Second)
	}
}

// loadNATSConfiguration fetches the Secret with NATS configuration.
// If present, hash is evaluated and stored (so to detect configuration changes)
// Configuration is used to connect to NATS server.
func (m *manager) loadMessagingConfiguration(ctx context.Context) *messagingConfig {
	for {
		secret := &corev1.Secret{}
		err := m.localClient.Get(ctx,
			types.NamespacedName{Namespace: m.sveltosNamespace, Name: natsSecretName}, secret)
		if err != nil {
			if apierrors.IsNotFound(err) {
				m.log.V(logs.LogInfo).Info("no messaging configuration")
				return nil
			}
			m.log.V(logs.LogInfo).Error(err, "failed to read messaging configuration")
			time.Sleep(time.Second)
			continue
		}

		configuration := messagingConfig{}
		err = json.Unmarshal(secret.Data[natsKey], &configuration)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to read NATS configuration")
		}

		m.messagingConfigurationHash = m.evaluateHash(secret)
		return &configuration
	}
}

func (m *manager) evaluateHash(secret *corev1.Secret) []byte {
	if secret.Data == nil {
		return nil
	}

	if _, ok := secret.Data[natsKey]; !ok {
		return nil
	}

	h := sha256.New()
	var config string
	config += string(secret.Data[natsKey])
	h.Write([]byte(config))
	return h.Sum(nil)
}

func (m *manager) reactToNATS(gvk *schema.GroupVersionKind, obj interface{}) {
	if gvk == nil {
		return
	}

	secretGVK := getSecretGVK()
	if !reflect.DeepEqual(*gvk, *secretGVK) {
		return
	}

	unstructuredSecret, ok := obj.(*unstructured.Unstructured)
	if !ok {
		m.log.V(logs.LogInfo).Info("not a unstructured.Unstructured")
		return
	}

	if unstructuredSecret.GetNamespace() == m.sveltosNamespace && unstructuredSecret.GetName() == natsSecretName {
		secret := &corev1.Secret{}
		err := runtime.DefaultUnstructuredConverter.FromUnstructured(unstructuredSecret.Object, secret)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to convert to Secret, Restarting")
			restart()
		}

		currentHash := m.evaluateHash(secret)
		if !reflect.DeepEqual(currentHash, m.messagingConfigurationHash) {
			m.log.V(logs.LogInfo).Info("nats configuration changed, restarting")
			restart()
		}
	}
}

func restart() {
	if killErr := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); killErr != nil {
		panic("kill -TERM failed")
	}
}

func (m *manager) isJSON(ce *event.Event) bool {
	contentType := ce.DataContentType()
	return strings.Contains(contentType, "application/json")
}

func (m *manager) evaluateCloudEvent(ctx context.Context, natsSubject string, ce *event.Event,
	logger logr.Logger) error {

	m.nats.RLock()
	// Copy queue content. That is only operation that
	// needs to be done in a mutex protect section
	eventSourceForCloudEvent := make([]string, len(m.natsEventSources))
	i := 0
	for k := range m.natsEventSources {
		eventSourceForCloudEvent[i] = k
		i++
	}
	m.nats.RUnlock()

	for i := range eventSourceForCloudEvent {
		err := m.processCloudEvent(ctx, natsSubject, ce, eventSourceForCloudEvent[i], logger)
		if err != nil {
			return err
		}
	}

	return nil
}

func (m *manager) processCloudEvent(ctx context.Context, natsSubject string, ce *event.Event,
	eventSourceName string, logger logr.Logger) error {

	eventSource := &libsveltosv1beta1.EventSource{}

	logger = logger.WithValues("eventSource", eventSourceName)
	logger.V(logs.LogDebug).Info("evaluating")

	err := m.localClient.Get(ctx, types.NamespacedName{Name: eventSourceName}, eventSource)
	if err != nil {
		if apierrors.IsNotFound(err) {
			return m.cleanEventReport(ctx, eventSourceName)
		}
		return err
	}

	if !eventSource.DeletionTimestamp.IsZero() {
		return m.cleanEventReport(ctx, eventSourceName)
	}

	ceJsonBytes, err := ce.MarshalJSON()
	if err != nil {
		logger.Error(err, "failed to marshal cloudEvent: %v", err)
		return err
	}

	for i := range eventSource.Spec.MessagingMatchCriteria {
		criteria := eventSource.Spec.MessagingMatchCriteria[i]
		if m.isCloudEventAMatch(ce, natsSubject, criteria) {
			logger.V(logs.LogDebug).Info("message is a match")

			err = m.createEventReport(ctx, eventSource, nil, nil, ceJsonBytes)
			if err != nil {
				logger.Error(err, "failed to create/update EventReport")
				return err
			}

			if m.sendReport {
				err = m.sendEventReport(ctx, eventSource)
				if err != nil {
					logger.Error(err, "failed to send EventReport")
					return err
				}
			}

			return nil
		}
	}

	return nil
}

func (m *manager) isCloudEventAMatch(ce *event.Event, natsSubject string,
	criteria libsveltosv1beta1.MessagingMatchCriteria) bool {

	isSubjectMatch := m.isStringMatchingRegex(criteria.Subject, natsSubject)

	isCESourceMatch := m.isStringMatchingRegex(criteria.CloudEventSource, ce.Source())

	isCESubjectMatch := m.isStringMatchingRegex(criteria.CloudEventSubject, ce.Subject())

	isCETypeMatch := m.isStringMatchingRegex(criteria.CloudEventType, ce.Type())

	if isSubjectMatch && isCESourceMatch && isCESubjectMatch && isCETypeMatch {
		return true
	}

	return false
}

func (m *manager) isStringMatchingRegex(regexString, stringToCheck string) bool {
	if regexString == "" {
		return true
	}
	r, err := regexp.Compile(regexString)
	if err != nil {
		m.log.V(logs.LogInfo).Error(err, fmt.Sprintf("regexp %s not valid", regexString))
		return false
	}
	return r.MatchString(stringToCheck)
}

// connectOptions returns NATS dial options and a list of temp file paths that must be
// removed by the caller once the connection is established (or the attempt abandoned).
func (m *manager) connectOptions(authorization messagingAuthorization) (options []nats.Option, tmpFiles []string) {
	if authorization.User != nil {
		options = append(options,
			nats.UserInfo(authorization.User.User, authorization.User.Password))
	}
	if authorization.Token != nil {
		options = append(options, nats.Token(*authorization.Token))
	}
	if authorization.ClientCert != nil {
		certPem, err := createTempFileWithContent(authorization.ClientCert.CertPem)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to create file with cert: %v")
			return options, tmpFiles
		}
		tmpFiles = append(tmpFiles, certPem)
		keyPem, err := createTempFileWithContent(authorization.ClientCert.KeyPem)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to create file with key")
			return options, tmpFiles
		}
		tmpFiles = append(tmpFiles, keyPem)
		options = append(options, nats.ClientCert(certPem, keyPem))
	}
	if authorization.RootCA != nil {
		rootCA, err := createTempFileWithContent(authorization.RootCA)
		if err != nil {
			m.log.V(logs.LogInfo).Error(err, "failed to create file with root CA")
			return options, tmpFiles
		}
		tmpFiles = append(tmpFiles, rootCA)
		options = append(options, nats.RootCAs(rootCA))
	}

	return options, tmpFiles
}

func createTempFileWithContent(data []byte) (string, error) {
	tmpfile, err := os.CreateTemp("", "tempfile.*")
	if err != nil {
		return "", err
	}
	defer tmpfile.Close() // Ensure the file is closed when we're done

	// Write the data to the temporary file
	_, err = tmpfile.Write(data)
	if err != nil {
		// Clean up if there's an error writing
		os.Remove(tmpfile.Name())
		return "", err
	}

	// Important: Flush the buffer to ensure all data is written to disk
	err = tmpfile.Sync()
	if err != nil {
		os.Remove(tmpfile.Name())
		return "", err
	}

	return tmpfile.Name(), nil
}
