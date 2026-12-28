{{- define "capsule-proxy.pod" -}}
metadata:
  {{- if or .Values.podAnnotations .Values.global.openshift.enabled }}
  annotations:
    {{- with .Values.podAnnotations }}
      {{- toYaml . | nindent 4 }}
    {{- end }}
    {{- with include "capsule-proxy.openshiftAnnotations" . }}
      {{- . | nindent 4 }}
    {{- end }}
  {{- end }}
  labels:
    app.kubernetes.io/component: "proxy"
    {{- include "capsule-proxy.selectorLabels" . | nindent 4 }}
    {{- with .Values.podLabels }}
      {{- toYaml . | nindent 4 }}
    {{- end }}
spec:
  {{- if eq .Values.kind "DaemonSet" }}
    {{- if .Values.daemonset.hostNetwork }}
  hostNetwork: true
  dnsPolicy: ClusterFirstWithHostNet
    {{- end }}
  {{- end }}
  {{- if include "capsule-proxy.hostUsersDisabled" (dict "hostUsers" .Values.hostUsers "root" .) }}
  hostUsers: false
  {{- end }}
  {{- with .Values.imagePullSecrets }}
  imagePullSecrets:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  serviceAccountName: {{ include "capsule-proxy.serviceAccountName" . }}
  {{- if include "capsule-proxy.securityContextEnabled" (dict "enabled" .Values.podSecurityContext.enabled "root" .) }}
  securityContext: {{- omit .Values.podSecurityContext "enabled" | toYaml | nindent 4 }}
  {{- end }}
  priorityClassName: {{ .Values.priorityClassName }}
  volumes:
  {{- with .Values.volumes }}
    {{- toYaml . | nindent 2 }}
  {{- end }}
  {{- if .Values.options.enableSSL }}
  - name: certs
    secret:
      secretName: {{ .Values.options.certificateVolumeName | default  (include "capsule-proxy.fullname" .) }}
      defaultMode: 420
  {{- end }}
  {{- if .Values.webhooks.enabled }}
  - name: webhook
    secret:
      secretName: {{ include "capsule-proxy.fullname" . }}-webhook-cert
      defaultMode: 420
  {{- end }}

  {{- with .Values.topologySpreadConstraints }}
  topologySpreadConstraints: {{- toYaml . | nindent 4 }}
  {{- end }}
  containers:
  - name: {{ .Chart.Name }}
    {{- if include "capsule-proxy.securityContextEnabled" (dict "enabled" .Values.securityContext.enabled "root" .) }}
    securityContext: {{- omit .Values.securityContext "enabled" | toYaml | nindent 6 }}
    {{- end }}
    image: {{ include "capsule-proxy.fullyQualifiedDockerImage" . }}
    imagePullPolicy: {{ .Values.image.pullPolicy }}
    args:
    - --listening-port={{ .Values.options.listeningPort }}
    - --capsule-configuration-name={{ .Values.options.capsuleConfigurationName }}
    - --require-capsule-user={{ .Values.options.requireCapsuleUser }}
    {{- range .Values.options.ignoredUserGroups }}
    - --ignored-user-group={{ . }}
    {{- end}}
    {{- range .Values.options.ignoredUsernames }}
    - --ignored-username={{ . }}
    {{- end}}
    - --zap-log-level={{ .Values.options.logLevel }}
    {{- if .Values.options.audit.enabled }}
    - --audit-enabled=true
    {{- range $resource, $verbs := .Values.options.audit.verbs }}
    - {{ printf "--audit-verbs=%s=%s" $resource (join "," $verbs) | quote }}
    {{- end }}
    {{- range $resource, $enabled := .Values.options.audit.returnedObjects }}
    {{- if $enabled }}
    - {{ printf "--audit-returned-object=%s" $resource | quote }}
    {{- end }}
    {{- end }}
    - --audit-watch-returned-objects={{ .Values.options.audit.watch.returnedObjects.enabled }}
    {{- end }}
    - --enable-ssl={{ .Values.options.enableSSL }}
    - --oidc-username-claim={{ .Values.options.oidcUsernameClaim }}
    - --enable-reflector={{ .Values.options.roleBindingReflector }}
    - --rolebindings-resync-period={{ .Values.options.rolebindingsResyncPeriod }}
    - --disable-caching={{ .Values.options.disableCaching }}
    - --auth-preferred-types={{ .Values.options.authPreferredTypes }}
    {{- if .Values.options.enableSSL }}
    - --ssl-cert-path={{ .Values.options.SSLDirectory }}/{{ .Values.options.SSLCertFileName }}
    - --ssl-key-path={{ .Values.options.SSLDirectory }}/{{ .Values.options.SSLKeyFileName }}
    {{- end }}
    - --client-connection-qps={{ .Values.options.clientConnectionQPS }}
    - --client-connection-burst={{ .Values.options.clientConnectionBurst }}
    - --enable-pprof={{ .Values.options.pprof }}
    - --enable-leader-election={{ .Values.options.leaderElection }}
    {{- range .Values.options.trustedProxyCidrs }}
    - --trusted-proxy-cidrs={{.}}
    {{- end }}
    {{- range .Values.options.ignoredImpersonationGroups }}
    - --ignored-impersonation-group={{.}}
    {{- end }}
    {{- with .Values.options.impersonationGroupRegexp }}
    - --impersonation-group-regexp={{.}}
    {{- end }}
    {{- if .Values.global.openshift.enabled }}
    - --public-paths=/.well-known/oauth-authorization-server
    {{- end }}
    {{- with .Values.options.extraArgs }}
    {{- toYaml . | nindent 4 }}
    {{- end }}
    env:
    - name: NAMESPACE
      valueFrom:
        fieldRef:
          fieldPath: metadata.namespace
    {{- with .Values.env }}
      {{- toYaml . | nindent 4 }}
    {{- end }}
    ports:
    - name: proxy
      protocol: TCP
      containerPort: {{ .Values.options.listeningPort }}
      {{- if eq .Values.kind "DaemonSet" }}
        {{- if .Values.daemonset.hostPort }}
      hostPort: {{ .Values.options.listeningPort }}
        {{- end }}
      {{- end }}
    - name: metrics
      containerPort: 8080
      protocol: TCP
    - name: probe
      containerPort: 8081
      protocol: TCP
    {{- if .Values.options.pprof }}
    - name: pprof
      containerPort: 8082
      protocol: TCP
    {{- end }}
    {{- if .Values.livenessProbe.enabled }}
    livenessProbe:
      {{- toYaml (omit .Values.livenessProbe "enabled") | nindent 6 }}
    {{- end }}
    {{- if .Values.readinessProbe.enabled }}
    readinessProbe:
      {{- toYaml (omit .Values.readinessProbe "enabled") | nindent 6 }}
    {{- end }}
    resources:
      {{- toYaml .Values.resources | nindent 12 }}
    volumeMounts:
    {{- with .Values.volumeMounts }}
      {{- toYaml . | nindent 4 }}
    {{- end }}
    {{- if .Values.options.enableSSL }}
    - mountPath: {{ .Values.options.SSLDirectory }}
      name: certs
    {{- end }}
    {{- if .Values.webhooks.enabled }}
    - mountPath: /tmp/k8s-webhook-server/serving-certs
      name: webhook
      readOnly: true
    {{- end }}
  {{- with .Values.nodeSelector }}
  nodeSelector:
    {{- toYaml . | nindent 8 }}
  {{- end }}
  {{- $affinity := deepCopy (.Values.affinity | default dict) }}
  {{- $antiAffinity := .Values.antiAffinity | default (dict "enabled" true) }}
  {{- if and $antiAffinity.enabled (eq .Values.kind "Deployment") (not (hasKey $affinity "podAntiAffinity")) }}
    {{- $_ := set $affinity "podAntiAffinity" (include "capsule-proxy.defaultPodAntiAffinity" . | fromYaml) }}
  {{- end }}
  {{- with $affinity }}
  affinity:
    {{- toYaml . | nindent 8 }}
  {{- end }}
  {{- with .Values.tolerations }}
  tolerations:
    {{- toYaml . | nindent 8 }}
  {{- end }}
  restartPolicy: {{ .Values.restartPolicy }}
{{- end -}}
