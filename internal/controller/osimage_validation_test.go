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

package controller

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	infrav1 "github.com/kairos-io/cluster-api-provider-kairos-fleet/api/v1alpha1"
)

var _ = Describe("KairosFleetMachine spec.osImage validation", func() {
	ctx := context.Background()
	n := 0

	create := func(source, version string) error {
		n++
		kfm := &infrav1.KairosFleetMachine{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("osimage-%d", n), Namespace: "default"},
			Spec: infrav1.KairosFleetMachineSpec{
				Group:   "workers",
				OSImage: &infrav1.OSImage{Source: source, Version: version},
			},
		}
		err := k8sClient.Create(ctx, kfm)
		if err == nil {
			DeferCleanup(func() { Expect(k8sClient.Delete(ctx, kfm)).To(Succeed()) })
		}
		return err
	}

	DescribeTable("accepts registry images",
		func(source, version string) {
			Expect(create(source, version)).To(Succeed())
		},
		Entry("oci", "oci:quay.io/kairos/hadron:v4.1.2", "v4.1.2"),
		Entry("docker", "docker:registry.example:5000/kairos:v4.1.2", "4.1.2"),
		Entry("a digest", "oci:quay.io/kairos/hadron@sha256:"+strings.Repeat("a", 64), "v4.1.2-k3s.1+build"),
	)

	DescribeTable("refuses other sources",
		func(source, version string) {
			Expect(create(source, version)).NotTo(Succeed())
		},
		Entry("a path on the node", "dir:/usr/local/image", "v4.1.2"),
		Entry("a file on the node", "file:/tmp/image.tar", "v4.1.2"),
		Entry("an image archive on the node", "ocifile:/tmp/image.tar", "v4.1.2"),
		Entry("no scheme", "quay.io/kairos/hadron:v4.1.2", "v4.1.2"),
		Entry("spaces", "oci:quay.io/kairos/hadron:v4.1.2 --debug", "v4.1.2"),
		Entry("too long", "oci:quay.io/"+strings.Repeat("a", 512), "v4.1.2"),
		Entry("a version with spaces", "oci:quay.io/kairos/hadron:v4.1.2", "v4.1.2 "),
		Entry("a version too long", "oci:quay.io/kairos/hadron:v4.1.2", strings.Repeat("1", 129)),
	)
})
