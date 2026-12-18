// SPDX-FileCopyrightText: Contributors to the Gardener project
//
// SPDX-License-Identifier: Apache-2.0

package scaler

import (
	"time"

	"k8s.io/utils/ptr"
)

const (
	defaultResourceCheckTimeout  = 5 * time.Second
	defaultResourceCheckInterval = 1 * time.Second
	defaultScaleResourceBackoff  = 100 * time.Millisecond
)

type scalerOption func(options *scalerOptions)

type scalerOptions struct {
	resourceCheckTimeout  *time.Duration
	resourceCheckInterval *time.Duration
	scaleResourceBackOff  *time.Duration
	infraAuthScaleDown    bool
}

func buildScalerOptions(options ...scalerOption) *scalerOptions {
	opts := new(scalerOptions)
	for _, opt := range options {
		opt(opts)
	}
	fillDefaultsOptions(opts)
	return opts
}

func withResourceCheckTimeout(timeout time.Duration) scalerOption {
	return func(options *scalerOptions) {
		options.resourceCheckTimeout = &timeout
	}
}

func withResourceCheckInterval(interval time.Duration) scalerOption {
	return func(options *scalerOptions) {
		options.resourceCheckInterval = &interval
	}
}

func withScaleResourceBackOff(interval time.Duration) scalerOption {
	return func(options *scalerOptions) {
		options.scaleResourceBackOff = &interval
	}
}

// withInfraAuthScaleDown marks the scaler as the infra-auth-error hold scaler. A scale-down performed by such a scaler
// additionally sets the InfraAuthScaleDownActive annotation on each resource. It is unexported; external callers obtain
// a hold scaler via NewInfraAuthHoldScaler.
func withInfraAuthScaleDown() scalerOption {
	return func(options *scalerOptions) {
		options.infraAuthScaleDown = true
	}
}

func fillDefaultsOptions(options *scalerOptions) {
	if options.resourceCheckTimeout == nil {
		options.resourceCheckTimeout = ptr.To(defaultResourceCheckTimeout)
	}
	if options.resourceCheckInterval == nil {
		options.resourceCheckInterval = ptr.To(defaultResourceCheckInterval)
	}
	if options.scaleResourceBackOff == nil {
		options.scaleResourceBackOff = ptr.To(defaultScaleResourceBackoff)
	}
}
