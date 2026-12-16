package utils

type IAsset interface {
	IsNative() bool
	GetDenom() string
}
