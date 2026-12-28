package service

import (
	"testing"
)

func TestReserveBackendPortNoCollisionAcrossConcurrentSameKey(t *testing.T) {
	t.Parallel()
	// Two reservations for the exact same key (or colliding FNV-1a keys like
	// barn-postgres-16.5-bookworm and barn-postgres-17.8-bookworm) must receive
	// distinct ports while held, and releasing allows reuse.
	r1, err := reserveBackendPort("127.0.0.1", "barn-postgres-16.5-bookworm")
	if err != nil {
		t.Fatalf("first reserve: %v", err)
	}
	defer r1.release()

	r2, err := reserveBackendPort("127.0.0.1", "barn-postgres-17.8-bookworm")
	if err != nil {
		t.Fatalf("second reserve: %v", err)
	}
	defer r2.release()

	if r1.port == r2.port {
		t.Fatalf("colliding keys received same backend port %d", r1.port)
	}

	reusedPort := r1.port
	r1.release()

	r3, err := reserveBackendPort("127.0.0.1", "barn-postgres-16.5-bookworm")
	if err != nil {
		t.Fatalf("re-reserve after release: %v", err)
	}
	defer r3.release()
	if r3.port != reusedPort {
		t.Fatalf("port after release = %d, want reused %d", r3.port, reusedPort)
	}
}
