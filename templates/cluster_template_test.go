/*
Copyright 2026.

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
package templates

import (
	"bytes"
	"errors"
	"io"
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

// loginFields are the KairosConfig fields the Kairos bootstrap webhook accepts
// as a login. It rejects a KairosConfig that sets none of them.
var loginFields = []string{"userPassword", "userPasswordSecretRef", "sshPublicKey", "githubUser"}

// kairosConfigTemplates returns every KairosConfigTemplate in a template file.
// clusterctl variables such as ${CLUSTER_NAME} are left in place: they are
// plain YAML strings, and only the presence of fields is checked here.
func kairosConfigTemplates(path string) []*unstructured.Unstructured {
	data, err := os.ReadFile(path)
	Expect(err).NotTo(HaveOccurred())

	var out []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		obj := map[string]any{}
		err := dec.Decode(&obj)
		if errors.Is(err, io.EOF) {
			break
		}
		Expect(err).NotTo(HaveOccurred())
		u := &unstructured.Unstructured{Object: obj}
		if u.GetKind() == "KairosConfigTemplate" {
			out = append(out, u)
		}
	}
	return out
}

var _ = Describe("cluster-template.yaml", func() {
	templates := kairosConfigTemplates("cluster-template.yaml")

	It("has a control-plane and a worker KairosConfigTemplate", func() {
		Expect(templates).To(HaveLen(2))
	})

	It("sets kubernetesVersion on every KairosConfigTemplate, which the CRD requires", func() {
		for _, t := range templates {
			v, found, err := unstructured.NestedString(t.Object, "spec", "template", "spec", "kubernetesVersion")
			Expect(err).NotTo(HaveOccurred())
			Expect(found).To(BeTrue(), "%s has no kubernetesVersion", t.GetName())
			Expect(v).NotTo(BeEmpty(), "%s has an empty kubernetesVersion", t.GetName())
		}
	})

	It("sets a login on every KairosConfigTemplate, which the bootstrap webhook requires", func() {
		for _, t := range templates {
			spec, _, err := unstructured.NestedMap(t.Object, "spec", "template", "spec")
			Expect(err).NotTo(HaveOccurred())
			Expect(spec).To(Or(
				HaveKey(loginFields[0]), HaveKey(loginFields[1]),
				HaveKey(loginFields[2]), HaveKey(loginFields[3]),
			), "%s sets none of %v", t.GetName(), loginFields)
		}
	})
})
