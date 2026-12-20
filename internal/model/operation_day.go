package model

import "time"

// OperationDay stores cumulative counts for one process and UTC date.
// Rewriting a snapshot after an uncertain commit cannot double count it.
type OperationDay struct {
	Day             string `gorm:"primaryKey;size:10"`
	Instance        string `gorm:"primaryKey;type:uuid"`
	OperationCounts `gorm:"embedded"`
}
type OperationCounts struct {
	Delivered, Deferred, Rejected                           int64
	DeliveryTime                                            time.Duration
	Verified, Malformed, BadSignature, KeyUnavailable       int64
	IdentityVerified, ProviderUnavailable, IdentityRejected int64
	LastDelivered, LastVerified                             int64
}
