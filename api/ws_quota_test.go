package api

import "testing"

func TestWSAdmissionQuotaEnforcesPerIPAndReturnsSlots(t *testing.T) {
	quota := newWSAdmissionQuota(3, 2)
	release1, ok := quota.acquire("192.0.2.1")
	if !ok {
		t.Fatal("first connection was rejected")
	}
	release2, ok := quota.acquire("192.0.2.1")
	if !ok {
		t.Fatal("second connection was rejected")
	}
	if _, ok := quota.acquire("192.0.2.1"); ok {
		t.Fatal("third connection from the same IP was admitted")
	}

	release3, ok := quota.acquire("192.0.2.2")
	if !ok {
		t.Fatal("connection from another IP was rejected before global capacity")
	}
	if _, ok := quota.acquire("192.0.2.3"); ok {
		t.Fatal("connection above global capacity was admitted")
	}

	release1()
	release1()
	if release4, ok := quota.acquire("192.0.2.1"); !ok {
		t.Fatal("released slot was not returned")
	} else {
		release4()
	}
	release2()
	release3()
}
