// Copyright (c) 2026 OpenFuyao Contributors.
// SPDX-License-Identifier: MulanPSL-2.0

package rootfsd

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/util/retry"
)

const (
	cleanupRecordLabel   = "rootpv.openfuyao.cn/lease-cleanup"
	cleanupRecordTimeout = 5 * time.Second
	cleanupLeaseID       = "rootpv.openfuyao.cn/lease-id"
	cleanupContainerID   = "rootpv.openfuyao.cn/container-id"
	cleanupNodeName      = "rootpv.openfuyao.cn/node-name"
)

// A lease ID is generated once for the target write layer. The container and
// node tie the record to the owner whose runtime and mounts were cleaned.
type leaseCleanupRecord struct {
	LeaseID     string
	ContainerID string
	NodeName    string
}

func (r leaseCleanupRecord) valid() bool {
	return r.LeaseID != "" && r.ContainerID != "" && r.NodeName != ""
}

func (r leaseCleanupRecord) name() string {
	return fmt.Sprintf("rootpv-lease-cleanup-%x", sha256.Sum256([]byte(r.LeaseID)))
}

func (r leaseCleanupRecord) matches(obj *coordinationv1.Lease) bool {
	return obj.DeletionTimestamp == nil && obj.Labels[cleanupRecordLabel] == "v1" &&
		obj.Annotations[cleanupLeaseID] == r.LeaseID && obj.Annotations[cleanupContainerID] == r.ContainerID &&
		obj.Annotations[cleanupNodeName] == r.NodeName
}

// LeaseCleanupStore keeps cleanup evidence in the RootPV installation namespace,
// where the next node can read it even if the PVC's original mount is gone.
type LeaseCleanupStore struct {
	records  coordinationclient.LeaseInterface
	consumed chan leaseCleanupRecord
}

// NewLeaseCleanupStore uses the node client scoped to the installation namespace.
func NewLeaseCleanupStore(records coordinationclient.LeaseInterface) *LeaseCleanupStore {
	return &LeaseCleanupStore{records: records, consumed: make(chan leaseCleanupRecord, 1024)}
}

// A released lease or an interrupted initialization can be reused without
// contacting the API server. Look for leftover evidence off the create path,
// only after the next lease has been committed to disk.
func (s *LeaseCleanupStore) consume(record leaseCleanupRecord) {
	select {
	case s.consumed <- record:
	default:
		log.Printf("rootfsd: cleanup queue full, skipping removal for lease %s", record.LeaseID)
	}
}

// Run removes obsolete evidence. Each attempt rechecks ownership before
// deleting. A failed removal must never roll back the newly acquired lease.
func (s *LeaseCleanupStore) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case record := <-s.consumed:
			err := retry.OnError(retry.DefaultBackoff, func(err error) bool {
				return ctx.Err() == nil && !apierrors.IsForbidden(err) && !apierrors.IsUnauthorized(err) &&
					!apierrors.IsConflict(err) && !errors.Is(err, errCleanupRecordMismatch)
			}, func() error {
				return s.Remove(ctx, record)
			})
			if err != nil {
				log.Printf("rootfsd: cannot remove obsolete cleanup record for lease %s: %v", record.LeaseID, err)
			}
		}
	}
}

// Record stores verified cleanup evidence or checks a previous matching write.
func (s *LeaseCleanupStore) Record(ctx context.Context, record leaseCleanupRecord) error {
	if !record.valid() {
		return fmt.Errorf("cleanup record requires lease, container and node identities")
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupRecordTimeout)
	defer cancel()
	_, err := s.records.Create(ctx, &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{
			Name:   record.name(),
			Labels: map[string]string{cleanupRecordLabel: "v1"},
			Annotations: map[string]string{
				cleanupLeaseID: record.LeaseID, cleanupContainerID: record.ContainerID, cleanupNodeName: record.NodeName,
			},
		},
	}, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return err
	}
	exists, err := s.Contains(ctx, record)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("existing cleanup record does not match lease owner")
	}
	return nil
}

// Contains reports whether the stored evidence matches all three owner identities.
func (s *LeaseCleanupStore) Contains(ctx context.Context, record leaseCleanupRecord) (bool, error) {
	obj, err := s.get(ctx, record)
	return obj != nil, err
}

// Remove deletes only the matching version of the verified cleanup record.
func (s *LeaseCleanupStore) Remove(ctx context.Context, record leaseCleanupRecord) error {
	ctx, cancel := context.WithTimeout(ctx, cleanupRecordTimeout)
	defer cancel()
	obj, err := s.get(ctx, record)
	if err != nil || obj == nil {
		return err
	}
	err = s.records.Delete(ctx, obj.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &obj.UID, ResourceVersion: &obj.ResourceVersion},
	})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

var errCleanupRecordMismatch = errors.New("cleanup record does not match lease owner")

func (s *LeaseCleanupStore) get(ctx context.Context, record leaseCleanupRecord) (*coordinationv1.Lease, error) {
	if !record.valid() {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, cleanupRecordTimeout)
	defer cancel()
	obj, err := s.records.Get(ctx, record.name(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !record.matches(obj) {
		return nil, errCleanupRecordMismatch
	}
	return obj, nil
}
