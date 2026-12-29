package config

import "os"

// Takes host:port, the same shape as the VPC CNI's INTROSPECTION_BIND_ADDRESS.
const IPAMD_INTROSPECTION_ADDRESS_ENV = "IPAMD_INTROSPECTION_ADDRESS"

const DefaultIpamdIntrospectionAddress = "localhost:61679"

// IpamdIntrospectionURL returns the ipamd introspection API base URL.
func IpamdIntrospectionURL() string {
	address := os.Getenv(IPAMD_INTROSPECTION_ADDRESS_ENV)
	if address == "" {
		address = DefaultIpamdIntrospectionAddress
	}
	return "http://" + address + "/v1/"
}
