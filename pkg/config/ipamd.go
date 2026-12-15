package config

import "os"

// Takes host:port, the same shape as the VPC CNI's INTROSPECTION_BIND_ADDRESS.
const IPAMD_INTROSPECTION_ADDRESS_ENV = "IPAMD_INTROSPECTION_ADDRESS"

const DefaultIpamdIntrospectionAddress = "localhost:61679"

// IpamdIntrospectionAddress returns the ipamd introspection API address
// (host:port).
func IpamdIntrospectionAddress() string {
	if address := os.Getenv(IPAMD_INTROSPECTION_ADDRESS_ENV); address != "" {
		return address
	}
	return DefaultIpamdIntrospectionAddress
}

// IpamdIntrospectionURL returns the ipamd introspection API base URL.
func IpamdIntrospectionURL() string {
	return "http://" + IpamdIntrospectionAddress() + "/v1/"
}
