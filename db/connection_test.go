package db

import (
	"fmt"

	"github.com/flanksource/duty/models"
	dutytypes "github.com/flanksource/duty/types"
	"github.com/google/uuid"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"

	v1 "github.com/flanksource/incident-commander/api/v1"
)

var _ = Describe("PersistConnectionFromCRD", func() {
	It("persists GitHub App credentials as a secret reference and installation properties", func() {
		var conn v1.Connection
		Expect(yaml.UnmarshalStrict([]byte(`
metadata:
  name: repository-app
  namespace: default
spec:
  github:
    url: https://git.example.com
    app:
      id: 123
      installationID: 456
      privateKey:
        valueFrom:
          secretKeyRef:
            name: repository-app
            key: private-key
`), &conn)).To(Succeed())
		uid := uuid.New()
		conn.UID = k8stypes.UID(uid.String())
		conn.Name += "-" + uid.String()

		Expect(PersistConnectionFromCRD(DefaultContext, &conn)).To(Succeed())

		var saved models.Connection
		Expect(DefaultContext.DB().First(&saved, "id = ?", uid).Error).To(Succeed())
		Expect(saved.Type).To(Equal(models.ConnectionTypeGithub))
		Expect(saved.URL).To(Equal("https://git.example.com"))
		Expect(saved.Password).To(BeEmpty())
		Expect(saved.Certificate).To(Equal("secret://repository-app/private-key"))
		Expect(saved.Properties).To(Equal(dutytypes.JSONStringMap{
			"authType":       "github-app",
			"appID":          "123",
			"installationID": "456",
		}))
	})

	It("returns error on invalid uid", func() {
		conn := &v1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "invalid-connection-uid-" + uuid.NewString(),
				Namespace:  "default",
				UID:        "not-a-uuid",
				Generation: 3,
			},
			Spec: v1.ConnectionSpec{
				HTTP: &v1.ConnectionHTTP{URL: "http://example.com"},
			},
		}

		err := PersistConnectionFromCRD(DefaultContext, conn)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("failed to parse uid"))

		var count int64
		err = DefaultContext.DB().Model(&models.Connection{}).
			Where("name = ? AND namespace = ? AND deleted_at IS NULL", conn.Name, conn.Namespace).
			Count(&count).Error
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(int64(0)))
	})

	It("persists connection and preserves status ref on success", func() {
		uid := uuid.New()
		conn := &v1.Connection{
			ObjectMeta: metav1.ObjectMeta{
				Name:       "valid-connection-" + uid.String(),
				Namespace:  "default",
				UID:        k8stypes.UID(uid.String()),
				Generation: 9,
			},
			Spec: v1.ConnectionSpec{
				HTTP: &v1.ConnectionHTTP{URL: "http://example.com"},
			},
		}

		err := PersistConnectionFromCRD(DefaultContext, conn)
		Expect(err).ToNot(HaveOccurred())
		Expect(conn.Status.Ref).To(Equal(fmt.Sprintf("connection://%s/%s", conn.Namespace, conn.Name)))

		var count int64
		err = DefaultContext.DB().Model(&models.Connection{}).
			Where("id = ? AND deleted_at IS NULL", uid).
			Count(&count).Error
		Expect(err).ToNot(HaveOccurred())
		Expect(count).To(Equal(int64(1)))
	})
})
