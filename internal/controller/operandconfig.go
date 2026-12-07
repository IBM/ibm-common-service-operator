//
// Copyright 2022 IBM Corporation
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
//

package controllers

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"

	utilyaml "github.com/ghodss/yaml"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/klog"
	"sigs.k8s.io/controller-runtime/pkg/client"

	apiv3 "github.com/IBM/ibm-common-service-operator/v4/api/v3"
	util "github.com/IBM/ibm-common-service-operator/v4/internal/controller/common"
	"github.com/IBM/ibm-common-service-operator/v4/internal/controller/constant"
	"github.com/IBM/ibm-common-service-operator/v4/internal/controller/rules"
)

var (
	nonDefaultProfileController = map[string]int{
		"turbo":      0,
		"turbonomic": 0,
		"vpa":        1,
	}
)

type Extreme string

const (
	Max Extreme = "max"
	Min Extreme = "min"
)

// mergeCRsIntoOperandConfig merges CRs by specific rules
func mergeCRsIntoOperandConfig(defaultMap map[string]interface{}, changedMap map[string]interface{}, rules map[string]interface{}, overwrite, directAssign bool) map[string]interface{} {
	if !overwrite {
		for key := range changedMap {
			filterChangedMapWithRules(key, changedMap[key], rules[key], changedMap)
		}
	}

	for key := range defaultMap {
		if reflect.DeepEqual(defaultMap[key], changedMap[key]) {
			continue
		}
		mergeChangedMap(key, defaultMap[key], changedMap[key], changedMap, directAssign)
	}
	return changedMap
}

// shrinkSize merges CRs by picking the extreme size (max or min)
func shrinkSize(defaultMap map[string]interface{}, changedMap map[string]interface{}, extreme Extreme) map[string]interface{} {
	//TODO: Only shrink the parameter with `Largest_value` rule
	// Create a deep copy of defaultMap to avoid modifying the original
	resultMap := make(map[string]interface{})
	for key, value := range defaultMap {
		// Deep copy maps and slices
		switch v := value.(type) {
		case map[string]interface{}:
			copiedMap := make(map[string]interface{})
			for k, val := range v {
				copiedMap[k] = val
			}
			resultMap[key] = copiedMap
		case []interface{}:
			copiedSlice := make([]interface{}, len(v))
			copy(copiedSlice, v)
			resultMap[key] = copiedSlice
		default:
			resultMap[key] = value
		}
	}

	// Now merge with extreme logic - this will modify resultMap in place
	for key := range defaultMap {
		if reflect.DeepEqual(defaultMap[key], changedMap[key]) {
			continue
		}
		mergeChangedMapWithExtremeSize(key, defaultMap[key], changedMap[key], resultMap, extreme)
	}

	// Also handle keys that exist in changedMap but not in defaultMap
	for key, value := range changedMap {
		if _, exists := defaultMap[key]; !exists {
			resultMap[key] = value
		}
	}

	return resultMap
}

func mergeProfileController(serviceControllerMappingSummary, serviceControllerMapping map[string]string) map[string]string {
	for operator, profileController := range serviceControllerMapping {
		if summaryProfileController, ok := serviceControllerMappingSummary[operator]; ok {
			// Independent profile controller has higher priority then default CS controller
			if _, ok := nonDefaultProfileController[profileController]; ok {
				if _, ok := nonDefaultProfileController[summaryProfileController]; !ok {
					serviceControllerMappingSummary[operator] = profileController
				}
			}
		} else {
			serviceControllerMappingSummary[operator] = profileController
		}
	}
	return serviceControllerMappingSummary
}

// mergeCSCRs merges CS configurations into csSummary, where csSummary is expected to be
// seeded from the base OperandConfig template. Resources that do not match a base
// resource are discarded (see mergeResourceArrays).
func mergeCSCRs(csSummary, csCR, ruleSlice []interface{}, serviceControllerMappingSummary map[string]string, opconNs string) []interface{} {
	return mergeCSCRsWithOptions(csSummary, csCR, ruleSlice, serviceControllerMappingSummary, opconNs, false)
}

// aggregateCSCRs accumulates configurations from multiple CommonService CRs into a summary
// that starts empty (no base template). Resources must be retained here so that the final
// merge against the base template (mergeServicesWithBase) can decide which ones are allowed.
func aggregateCSCRs(csSummary, csCR, ruleSlice []interface{}, serviceControllerMappingSummary map[string]string, opconNs string) []interface{} {
	return mergeCSCRsWithOptions(csSummary, csCR, ruleSlice, serviceControllerMappingSummary, opconNs, true)
}

func mergeCSCRsWithOptions(csSummary, csCR, ruleSlice []interface{}, serviceControllerMappingSummary map[string]string, opconNs string, allowNewResources bool) []interface{} {
	for _, operator := range csCR {
		operatorName := operator.(map[string]interface{})["name"].(string)
		summaryCR := getItemByName(csSummary, operatorName)
		rules := getItemByName(ruleSlice, operatorName)
		if summaryCR == nil {
			summaryCR = map[string]interface{}{
				"name": operatorName,
				"spec": map[string]interface{}{},
			}
			if allowNewResources {
				summaryCR.(map[string]interface{})["resources"] = []interface{}{}
			}
		} else {
			summaryCRMap := summaryCR.(map[string]interface{})
			if summaryCRMap["spec"] == nil {
				summaryCRMap["spec"] = map[string]interface{}{}
			}
			if allowNewResources && summaryCRMap["resources"] == nil {
				summaryCRMap["resources"] = []interface{}{}
			}
		}
		serviceController := serviceControllerMappingSummary["profileController"]
		if controller, ok := serviceControllerMappingSummary[operatorName]; ok {
			serviceController = controller
		}
		if operator.(map[string]interface{})["spec"] != nil {
			for cr, spec := range operator.(map[string]interface{})["spec"].(map[string]interface{}) {
				if _, ok := nonDefaultProfileController[serviceController]; ok {
					// clean up merged CS CR
					operator.(map[string]interface{})["spec"].(map[string]interface{})[cr] = resetResourceInTemplate(spec.(map[string]interface{}), cr, rules)
				}
				if summaryCR.(map[string]interface{})["spec"].(map[string]interface{})[cr] == nil {
					summaryCR.(map[string]interface{})["spec"].(map[string]interface{})[cr] = map[string]interface{}{}
				}
				if rules != nil && rules.(map[string]interface{})["spec"] != nil && rules.(map[string]interface{})["spec"].(map[string]interface{})[cr] != nil {
					ruleForCR := rules.(map[string]interface{})["spec"].(map[string]interface{})[cr].(map[string]interface{})
					sizeForCR := summaryCR.(map[string]interface{})["spec"].(map[string]interface{})[cr].(map[string]interface{})
					klog.V(2).Infof("Merging CR %s for operator %s: comparing accumulated summary with new spec", cr, operatorName)
					summaryCR.(map[string]interface{})["spec"].(map[string]interface{})[cr] = mergeCRsIntoOperandConfig(sizeForCR, spec.(map[string]interface{}), ruleForCR, false, false)
				} else {
					sizeForCR := summaryCR.(map[string]interface{})["spec"].(map[string]interface{})[cr].(map[string]interface{})
					summaryCR.(map[string]interface{})["spec"].(map[string]interface{})[cr] = mergeSizeProfile(sizeForCR, spec.(map[string]interface{}))
				}
			}
			csSummary = setSpecByName(csSummary, operator.(map[string]interface{})["name"].(string), summaryCR.(map[string]interface{})["spec"])
		}

		// Merge resources: preserve base resources and merge/add CS resources
		// This fixes the bug where base-only resources (like Certificates) were lost
		if operator.(map[string]interface{})["resources"] != nil || (summaryCR != nil && summaryCR.(map[string]interface{})["resources"] != nil) {
			// Get base resources from summary (these must be preserved)
			baseResources := []interface{}{}
			if summaryCR != nil && summaryCR.(map[string]interface{})["resources"] != nil {
				baseResources = summaryCR.(map[string]interface{})["resources"].([]interface{})
			}

			// Get CS resources to merge
			csResources := []interface{}{}
			if operator.(map[string]interface{})["resources"] != nil {
				csResources = operator.(map[string]interface{})["resources"].([]interface{})
			}

			// Merge resources: update base with CS overrides, preserve base-only resources
			mergedResources := mergeResourceArraysWithOptions(baseResources, csResources, opconNs, serviceController, allowNewResources)

			// Set the merged resources. In strict mode, do not create or set a resources
			// key solely to carry an empty resources list.
			existingEntry := getItemByName(csSummary, operator.(map[string]interface{})["name"].(string))
			shouldSetResources := allowNewResources || len(mergedResources) > 0
			if !allowNewResources && existingEntry != nil {
				_, hasResources := existingEntry.(map[string]interface{})["resources"]
				shouldSetResources = shouldSetResources || hasResources
			}
			if shouldSetResources {
				csSummary = setResByName(csSummary, operator.(map[string]interface{})["name"].(string), mergedResources)
			}
		}
	}
	return csSummary
}

// toStringMap safely converts an interface{} to map[string]interface{}.
// Returns nil and false if the conversion fails.
func toStringMap(v interface{}) (map[string]interface{}, bool) {
	m, ok := v.(map[string]interface{})
	return m, ok
}

// getStringField safely extracts a string field from a resource map.
func getStringField(m map[string]interface{}, key string) string {
	if v, ok := m[key]; ok {
		if s, ok := v.(string); ok {
			return s
		}
	}
	return ""
}

// mergeResourceArrays merges base resources with CS resources, preserving base-only resources
// and allowing CS resources to override matching base resources.
// Base resource ordering is preserved: matched base resources are replaced in-place.
// CS resources that do not match a base resource by (apiVersion, kind, name, namespace)
// are discarded: only overrides of pre-defined base template resources are accepted.
func mergeResourceArrays(baseResources, csResources []interface{}, opconNs string, serviceController string) []interface{} {
	return mergeResourceArraysWithOptions(baseResources, csResources, opconNs, serviceController, false)
}

// mergeResourceArraysWithOptions implements mergeResourceArrays. When allowNewResources is true,
// unmatched CS resources are appended; this is only valid while aggregating CS CRs before the
// result is merged against the base template.
func mergeResourceArraysWithOptions(baseResources, csResources []interface{}, opconNs string, serviceController string, allowNewResources bool) []interface{} {
	// Map from base index → merged result (populated during CS resource iteration)
	mergedByBaseIndex := make(map[int]interface{})
	// Track which CS resources matched a base resource
	matchedCSIndices := make(map[int]bool)

	// First pass: find matches between CS and base resources, merge them
	for csIdx, csResource := range csResources {
		csMap, ok := toStringMap(csResource)
		if !ok {
			klog.Warningf("Skipping CS resource: unexpected type %T", csResource)
			matchedCSIndices[csIdx] = true // mark as handled (skipped)
			continue
		}

		csApiVersion := getStringField(csMap, "apiVersion")
		csKind := getStringField(csMap, "kind")
		csName := getStringField(csMap, "name")
		csNamespace := getStringField(csMap, "namespace")

		// Validate required fields
		if csApiVersion == "" || csKind == "" || csName == "" {
			klog.Warningf("Skipping CS resource %s/%s/%s/%s: missing required fields", csApiVersion, csKind, csName, csNamespace)
			matchedCSIndices[csIdx] = true // mark as handled (skipped)
			continue
		}

		// Default namespace to opconNs if not set
		if csNamespace == "" {
			csNamespace = opconNs
		}

		// Find matching base resource
		for baseIdx, baseResource := range baseResources {
			if _, alreadyMerged := mergedByBaseIndex[baseIdx]; alreadyMerged {
				continue // Already matched by another CS resource
			}

			baseMap, ok := toStringMap(baseResource)
			if !ok {
				continue
			}

			baseApiVersion := getStringField(baseMap, "apiVersion")
			baseKind := getStringField(baseMap, "kind")
			baseName := getStringField(baseMap, "name")
			baseNamespace := getStringField(baseMap, "namespace")
			if baseNamespace == "" {
				baseNamespace = opconNs
			}

			// Check if resources match by GVK+Name+Namespace
			if baseApiVersion == csApiVersion && baseKind == csKind && baseName == csName && baseNamespace == csNamespace {
				// Merge CS resource into base resource (CS takes precedence)
				// Parameters: (defaultMap, changedMap, directAssign) - returns changedMap with defaultMap merged in
				// We want CS to override base, so base is default and CS is changed
				mergedResource := mergeCRsIntoOperandConfigWithDefaultRules(baseMap, csMap, false)

				// Post-merge cleanup: when a CNPG Cluster resource carries replica config
				// (i.e. bootstrap.pg_basebackup is present), remove bootstrap.initdb from
				// the merged result. The merge framework cannot express deletion via nil, so
				// we handle it here explicitly.
				if csKind == "Cluster" && csApiVersion == "pg.ibm.com/v1" {
					if dataMap, ok := toStringMap(mergedResource["data"]); ok {
						if specMap, ok := toStringMap(dataMap["spec"]); ok {
							if bootstrap, ok := toStringMap(specMap["bootstrap"]); ok {
								if _, hasPgBaseBackup := bootstrap["pg_basebackup"]; hasPgBaseBackup {
									delete(bootstrap, "initdb")
									klog.Infof("Removed bootstrap.initdb from Cluster %s/%s (replica mode: pg_basebackup present)", csNamespace, csName)
								}
							}
						}
					}
				}

				// Apply profile controller cleanup if needed
				if _, ok := nonDefaultProfileController[serviceController]; ok {
					if isOpResourceExists(mergedResource) {
						klog.V(2).Info("Applying profile controller cleanup to merged resource")
						if dataMap, ok := toStringMap(mergedResource["data"]); ok {
							if specMap, ok := toStringMap(dataMap["spec"]); ok {
								if resources, ok := toStringMap(specMap["resources"]); ok {
									if limits, ok := toStringMap(resources["limits"]); ok {
										limits["cpu"] = struct{}{}
									}
								}
							}
						}
					}
				}

				mergedByBaseIndex[baseIdx] = mergedResource
				matchedCSIndices[csIdx] = true
				break
			}
		}
	}

	// Second pass: build result in base order, replacing matched base resources with merged results
	mergedResources := make([]interface{}, 0, len(baseResources)+len(csResources))
	for i, baseResource := range baseResources {
		if merged, ok := mergedByBaseIndex[i]; ok {
			mergedResources = append(mergedResources, merged)
		} else {
			mergedResources = append(mergedResources, baseResource)
		}
	}

	// Third pass: CS-only resources (those that didn't match any base resource).
	// They are appended only when aggregating; otherwise they are logged and discarded so
	// that CommonService CRs cannot inject arbitrary resources into the shared OperandConfig.
	for csIdx, csResource := range csResources {
		if matchedCSIndices[csIdx] {
			continue
		}
		if allowNewResources {
			mergedResources = append(mergedResources, csResource)
			continue
		}
		if csMap, ok := toStringMap(csResource); ok {
			klog.Warningf("Discarding CS resource %s/%s/%s/%s: no matching resource in the base OperandConfig template",
				getStringField(csMap, "apiVersion"), getStringField(csMap, "kind"), getStringField(csMap, "name"), getStringField(csMap, "namespace"))
		}
	}

	klog.V(2).Infof("Merged resources: %d base + %d CS = %d total (preserved %d base-only)",
		len(baseResources), len(csResources), len(mergedResources), len(baseResources)-len(mergedByBaseIndex))

	return mergedResources
}

// mergeCRsIntoOperandConfig merges CRs by specific rules
func mergeCRsIntoOperandConfigWithDefaultRules(defaultMap map[string]interface{}, changedMap map[string]interface{}, directAssign bool) map[string]interface{} {
	for key := range defaultMap {
		if reflect.DeepEqual(defaultMap[key], changedMap[key]) {
			continue
		}
		mergeChangedMap(key, defaultMap[key], changedMap[key], changedMap, directAssign)
	}

	// Also preserve keys from changedMap that don't exist in defaultMap
	// This ensures fields from the CR are not lost during merge
	for key, value := range changedMap {
		if _, exists := defaultMap[key]; !exists {
			// Key exists in changedMap but not in defaultMap, preserve it
			changedMap[key] = value
		}
	}

	return changedMap
}

func filterChangedMapWithRules(key string, changedMap interface{}, rules interface{}, finalMap map[string]interface{}) {
	switch changedMap.(type) {
	case map[string]interface{}:
		// For map types, recursively filter if rules exist and are also a map
		if rules != nil {
			if _, ok := rules.(map[string]interface{}); ok {
				rulesRef := rules.(map[string]interface{})
				changedMapRef := changedMap.(map[string]interface{})
				for newKey := range changedMapRef {
					filterChangedMapWithRules(newKey, changedMapRef[newKey], rulesRef[newKey], finalMap[key].(map[string]interface{}))
				}
			}
			// If rules exist but are not a map, keep the field (don't delete)
			// This preserves fields that aren't in the rules
		}
		// If rules is nil, keep the map and all its contents (no filtering)
	default:
		// For non-map types, keep them regardless of rules
		// This preserves boolean/string/number fields that aren't explicitly in rules
	}
}

func mergeChangedMap(key string, defaultMap interface{}, changedMap interface{}, finalMap map[string]interface{}, directAssign bool) {
	if !reflect.DeepEqual(defaultMap, changedMap) {
		switch defaultMap := defaultMap.(type) {
		case map[string]interface{}:
			//Check that the changed map value doesn't contain this map at all and is nil
			if changedMap == nil {
				finalMap[key] = defaultMap
			} else if _, ok := changedMap.(map[string]interface{}); ok { //Check that the changed map value is also a map[string]interface
				defaultMapRef := defaultMap
				changedMapRef := changedMap.(map[string]interface{})
				// Ensure finalMap[key] points to changedMapRef (or create if nil)
				if finalMap[key] == nil {
					finalMap[key] = changedMapRef
				}
				// Now recurse into the map that's stored in finalMap[key]
				targetMap := finalMap[key].(map[string]interface{})
				// First, process all keys from defaultMap
				for newKey := range defaultMapRef {
					mergeChangedMap(newKey, defaultMapRef[newKey], changedMapRef[newKey], targetMap, directAssign)
				}
				// Then, process keys that exist only in changedMap (not in defaultMap)
				for newKey := range changedMapRef {
					if _, exists := defaultMapRef[newKey]; !exists {
						// This key only exists in changedMap, add it to targetMap
						targetMap[newKey] = changedMapRef[newKey]
					}
				}
			}
		case []interface{}:
			//Check that the changed map value doesn't contain this map at all and is nil
			if changedMap == nil {
				finalMap[key] = defaultMap
			} else if _, ok := changedMap.([]interface{}); ok { //Check that the changed map value is also a []interface
				defaultMapRef := defaultMap
				changedMapRef := changedMap.([]interface{})
				for i := range defaultMapRef {
					if _, ok := defaultMapRef[i].(map[string]interface{}); ok {
						if len(changedMapRef) <= i {
							finalMap[key] = append(finalMap[key].([]interface{}), defaultMapRef[i])
						} else {

							for newKey := range defaultMapRef[i].(map[string]interface{}) {
								mergeChangedMap(newKey, defaultMapRef[i].(map[string]interface{})[newKey], changedMapRef[i].(map[string]interface{})[newKey], finalMap[key].([]interface{})[i].(map[string]interface{}), directAssign)
							}
						}
					}
				}
			}
		default:
			if changedMap == nil {
				finalMap[key] = defaultMap
			} else {
				var comparableKeys = map[string]bool{
					"replicas":          true,
					"cpu":               true,
					"memory":            true,
					"ephemeral-storage": true,
					"profile":           true,
					"fipsEnabled":       true,
					"fips_enabled":      true,
					"instances":         true,
					"max_connections":   true,
					"shared_buffers":    true,
					"size":              true,
				}
				if _, ok := comparableKeys[key]; ok {
					if directAssign {
						finalMap[key] = changedMap
					} else {
						finalMap[key], _ = rules.ResourceComparison(defaultMap, changedMap)
					}
				} else {
					// For non-comparable keys, handle based on directAssign flag
					if directAssign {
						// When directAssign is true, use changedMap if it has a meaningful value, otherwise use defaultMap
						if changedMap == "" || changedMap == nil {
							finalMap[key] = defaultMap
						} else {
							finalMap[key] = changedMap
						}
					} else {
						// When directAssign is false, only set if changedMap has a non-empty, non-false value
						if changedMap != "" && changedMap != nil && changedMap != false {
							finalMap[key] = changedMap
						}
					}
				}
			}
		}
	}
}

func mergeChangedMapWithExtremeSize(key string, defaultMap interface{}, changedMap interface{}, finalMap map[string]interface{}, extreme Extreme) {
	if !reflect.DeepEqual(defaultMap, changedMap) {
		switch changedMap.(type) {
		case map[string]interface{}:
			if _, ok := defaultMap.(map[string]interface{}); ok {
				defaultMapRef := defaultMap.(map[string]interface{})
				changedMapRef := changedMap.(map[string]interface{})
				for newKey := range changedMapRef {
					mergeChangedMapWithExtremeSize(newKey, defaultMapRef[newKey], changedMapRef[newKey], finalMap[key].(map[string]interface{}), extreme)
				}
			}
		case []interface{}:
			if _, ok := defaultMap.([]interface{}); ok {
				defaultMapRef := defaultMap.([]interface{})
				changedMapRef := changedMap.([]interface{})
				for i := range changedMapRef {
					for newKey := range changedMapRef[i].(map[string]interface{}) {
						if _, ok := defaultMapRef[i].(map[string]interface{}); ok {
							mergeChangedMapWithExtremeSize(newKey, defaultMapRef[i].(map[string]interface{})[newKey], changedMapRef[i].(map[string]interface{})[newKey], finalMap[key].([]interface{})[i].(map[string]interface{}), extreme)
						}
					}
				}
			}
		default:
			//Check if the value was set, otherwise set it
			if changedMap != nil && defaultMap != nil {
				if extreme == Max {
					finalMap[key], _ = rules.ResourceComparison(defaultMap, changedMap)
				} else if extreme == Min {
					_, finalMap[key] = rules.ResourceComparison(defaultMap, changedMap)
				}
			} else if changedMap != nil && defaultMap == nil {
				finalMap[key] = changedMap
			}
		}
	}
}

// mergeSizeProfile deep merge two configs
func mergeSizeProfile(defaultMap map[string]interface{}, changedMap map[string]interface{}) map[string]interface{} {
	for key := range defaultMap {
		if reflect.DeepEqual(defaultMap[key], changedMap[key]) {
			continue
		}
		deepMergeTwoMaps(key, defaultMap[key], changedMap[key], changedMap)
	}

	// Also preserve keys from changedMap that don't exist in defaultMap
	// This ensures fields the CR are not lost during merge
	for key, value := range changedMap {
		if _, exists := defaultMap[key]; !exists {
			// Key exists in changedMap but not in defaultMap, preserve it
			changedMap[key] = value
		}
	}

	return changedMap
}

func deepMergeTwoMaps(key string, defaultMap interface{}, changedMap interface{}, finalMap map[string]interface{}) {
	switch defaultMap := defaultMap.(type) {
	case map[string]interface{}:
		//Check that the changed map value doesn't contain this map at all and is nil
		if changedMap == nil {
			finalMap[key] = defaultMap
		} else if _, ok := changedMap.(map[string]interface{}); ok { //Check that the changed map value is also a map[string]interface
			defaultMapRef := defaultMap
			changedMapRef := changedMap.(map[string]interface{})
			for newKey := range defaultMapRef {
				deepMergeTwoMaps(newKey, defaultMapRef[newKey], changedMapRef[newKey], finalMap[key].(map[string]interface{}))
			}
		}
	case []interface{}:
		//Check that the changed map value doesn't contain this map at all and is nil
		if changedMap == nil {
			finalMap[key] = defaultMap
		} else if _, ok := changedMap.([]interface{}); ok { //Check that the changed map value is also a []interface
			defaultMapRef := defaultMap
			changedMapRef := changedMap.([]interface{})
			for i := range defaultMapRef {
				if _, ok := defaultMapRef[i].(map[string]interface{}); ok {
					if len(changedMapRef) <= i {
						finalMap[key] = append(finalMap[key].([]interface{}), defaultMapRef[i])
					} else {

						for newKey := range defaultMapRef[i].(map[string]interface{}) {
							deepMergeTwoMaps(newKey, defaultMapRef[i].(map[string]interface{})[newKey], changedMapRef[i].(map[string]interface{})[newKey], finalMap[key].([]interface{})[i].(map[string]interface{}))
						}
					}
				}
			}
		}
	default:
		//Check if the value was set, otherwise set it
		if changedMap == nil {
			finalMap[key] = defaultMap
		}
	}
}

func (r *CommonServiceReconciler) updateOperandConfig(ctx context.Context, newConfigs []interface{}, serviceControllerMapping map[string]string) (bool, error) {
	// 1. Get existing OperandConfig
	opcon := util.NewUnstructured("operator.ibm.com", "OperandConfig", "v1alpha1")
	opconKey := types.NamespacedName{
		Name:      "common-service",
		Namespace: r.Bootstrap.CSData.ServicesNs,
	}
	if err := r.Reader.Get(ctx, opconKey, opcon); err != nil {
		klog.Errorf("Failed to get OperandConfig %s: %v", opconKey.String(), err)
		return true, err
	}

	// 2. Get base template services (fresh from template, not from current OperandConfig)
	baseTemplateServices, err := r.getBaseTemplateServices()
	if err != nil {
		klog.Errorf("Failed to get base template services: %v", err)
		return true, err
	}

	// 3. Build desired state from ALL CommonService CRs
	csDesiredServices, _, err := r.buildDesiredStateFromAllCRs(ctx)
	if err != nil {
		klog.Errorf("Failed to build desired state from CommonService CRs: %v", err)
		return true, err
	}

	// 4. Apply extreme size handling to CS desired state
	ruleSlice, err := convertStringToSlice(rules.ConfigurationRules)
	if err != nil {
		klog.Errorf("Failed to convert configuration rules: %v", err)
		return true, err
	}

	csDesiredServices, err = r.getExtremeizes(ctx, csDesiredServices, ruleSlice, Max)
	if err != nil {
		klog.Errorf("Failed to apply extreme size handling: %v", err)
		return true, err
	}

	// 5. Merge CS configurations with base template services
	// This ensures: base template + current CS CR = final OperandConfig
	// If a resource is removed from CS CR, it won't be in the final result
	mergedServices := r.mergeServicesWithBase(baseTemplateServices, csDesiredServices, ruleSlice)

	// 6. Calculate hashes for comparison
	mergedHash, err := util.CalculateResourceHash(map[string]interface{}{"services": mergedServices})
	if err != nil {
		klog.Errorf("Failed to calculate hash for merged services: %v", err)
		return true, err
	}

	// Get current services for comparison
	currentServices, ok := opcon.Object["spec"].(map[string]interface{})["services"].([]interface{})
	if !ok {
		klog.Errorf("Failed to extract current services from OperandConfig")
		return true, fmt.Errorf("invalid OperandConfig structure")
	}

	currentHash, err := util.CalculateResourceHash(map[string]interface{}{"services": currentServices})
	if err != nil {
		klog.Errorf("Failed to calculate hash for existing services: %v", err)
		return true, err
	}

	// 7. Compare hashes - if equal, no update needed
	if mergedHash == currentHash {
		klog.V(2).Infof("OperandConfig services unchanged (hash match: %s)", currentHash)
		return true, nil
	}

	// 8. Hashes differ - replace entire services array with merged result
	klog.Infof("Updating OperandConfig services (hash changed: %s -> %s)", currentHash, mergedHash)
	opcon.Object["spec"].(map[string]interface{})["services"] = mergedServices

	if err := r.Update(ctx, opcon); err != nil {
		klog.Errorf("Failed to update OperandConfig %s: %v", opconKey.String(), err)
		return true, err
	}

	klog.Infof("Successfully updated OperandConfig %s with new services configuration", opconKey.String())
	return false, nil
}

// getBaseTemplateServices returns the base services from the OperandConfig template
// This ensures we always start with the fresh template, not the current OperandConfig state
func (r *CommonServiceReconciler) getBaseTemplateServices() ([]interface{}, error) {
	// Get base template configs using common utility
	configs := util.GetBaseOperandConfigList()

	concatenatedCon, err := constant.ConcatenateConfigs(constant.CSV4OpCon, configs, r.Bootstrap.CSData)
	if err != nil {
		return nil, fmt.Errorf("failed to concatenate base configs: %v", err)
	}

	// Use common utility function to parse and extract services
	services, err := util.ParseOperandConfigServices(concatenatedCon)
	if err != nil {
		return nil, fmt.Errorf("failed to parse base config: %v", err)
	}

	return services, nil
}

// mergeServicesWithBase merges CommonService configurations with base OperandConfig services
// This ensures base-only services are preserved while CS configs are applied
func (r *CommonServiceReconciler) mergeServicesWithBase(baseServices, csServices, ruleSlice []interface{}) []interface{} {
	// Create a map of CS service names for quick lookup
	csServiceMap := make(map[string]interface{})
	for _, csService := range csServices {
		if csMap, ok := csService.(map[string]interface{}); ok {
			if name, ok := csMap["name"].(string); ok {
				csServiceMap[name] = csService
			}
		}
	}

	// Start with base services and merge CS configurations
	result := make([]interface{}, 0, len(baseServices))
	processedCSServices := make(map[string]bool)

	for _, baseService := range baseServices {
		baseMap, ok := baseService.(map[string]interface{})
		if !ok {
			result = append(result, baseService)
			continue
		}

		serviceName, ok := baseMap["name"].(string)
		if !ok {
			result = append(result, baseService)
			continue
		}

		// Check if this service has CS configuration
		if csService, exists := csServiceMap[serviceName]; exists {
			// Merge CS config into base service
			csMap := csService.(map[string]interface{})
			mergedService := r.mergeServiceConfig(baseMap, csMap, serviceName, ruleSlice)
			result = append(result, mergedService)
			processedCSServices[serviceName] = true
		} else {
			// No CS config for this service, keep base as-is
			result = append(result, baseService)
		}
	}

	// Add any CS-only services that weren't in base (e.g. ibm-apicatalog, which is only
	// configured through spec by size/feature templates). Their "resources" are dropped:
	// there is no base resource list to override, and a CS CR must not introduce new resources.
	for _, csService := range csServices {
		if csMap, ok := csService.(map[string]interface{}); ok {
			if name, ok := csMap["name"].(string); ok {
				if !processedCSServices[name] {
					if resources, hasResources := csMap["resources"]; hasResources {
						if resourceSlice, ok := resources.([]interface{}); ok && len(resourceSlice) > 0 {
							klog.Warningf("Discarding resources of service %q: service is not defined in the base OperandConfig template", name)
						}
						stripped := make(map[string]interface{}, len(csMap))
						for k, v := range csMap {
							if k != "resources" {
								stripped[k] = v
							}
						}
						csService = stripped
					}
					result = append(result, csService)
				}
			}
		}
	}

	return result
}

// mergeServiceConfig merges a single service configuration from CS into base
func (r *CommonServiceReconciler) mergeServiceConfig(baseService, csService map[string]interface{}, serviceName string, ruleSlice []interface{}) map[string]interface{} {
	result := make(map[string]interface{})

	// Deep copy base service to avoid modifying the original
	for k, v := range baseService {
		// Deep copy maps to avoid reference sharing
		if vMap, ok := v.(map[string]interface{}); ok {
			copiedMap := make(map[string]interface{})
			for mk, mv := range vMap {
				copiedMap[mk] = mv
			}
			result[k] = copiedMap
		} else {
			result[k] = v
		}
	}

	// Get rules for this service
	rules := getItemByName(ruleSlice, serviceName)

	// Merge spec if present in CS config
	if csService["spec"] != nil {
		if result["spec"] == nil {
			result["spec"] = make(map[string]interface{})
		}

		baseSpec, baseSpecOk := result["spec"].(map[string]interface{})
		csSpec, csSpecOk := csService["spec"].(map[string]interface{})

		if baseSpecOk && csSpecOk {
			// Merge each CR in spec
			for crName, csSpecValue := range csSpec {
				if baseSpec[crName] == nil {
					baseSpec[crName] = csSpecValue
				} else if rules != nil && rules.(map[string]interface{})["spec"] != nil {
					// Apply rules-based merge
					ruleForCR := rules.(map[string]interface{})["spec"].(map[string]interface{})[crName]
					if ruleForCR != nil {
						baseSpec[crName] = mergeCRsIntoOperandConfig(
							baseSpec[crName].(map[string]interface{}),
							csSpecValue.(map[string]interface{}),
							ruleForCR.(map[string]interface{}),
							false,
							false,
						)
					} else {
						// No rules, use deep merge
						baseSpec[crName] = mergeSizeProfile(
							baseSpec[crName].(map[string]interface{}),
							csSpecValue.(map[string]interface{}),
						)
					}
				} else {
					// No rules, use deep merge
					if baseSpecMap, ok := baseSpec[crName].(map[string]interface{}); ok {
						if csSpecMap, ok := csSpecValue.(map[string]interface{}); ok {
							baseSpec[crName] = mergeSizeProfile(baseSpecMap, csSpecMap)
						}
					}
				}
			}
		}
	}

	// Merge resources if present in CS config
	if csService["resources"] != nil {
		baseResources := []interface{}{}
		if result["resources"] != nil {
			baseResources = result["resources"].([]interface{})
		}
		csResources := csService["resources"].([]interface{})

		// Use existing resource merge logic
		result["resources"] = mergeResourceArrays(baseResources, csResources, r.CSData.ServicesNs, "default")
	}

	// Copy managementStrategy if present
	if csService["managementStrategy"] != nil {
		result["managementStrategy"] = csService["managementStrategy"]
	}

	return result
}

func isOpResourceExists(opResource interface{}) bool {
	resMap, ok := toStringMap(opResource)
	if !ok {
		klog.V(2).Info("Resource is not a map")
		return false
	}
	dataMap, ok := toStringMap(resMap["data"])
	if !ok {
		klog.V(2).Info("Resource has no data field")
		return false
	}
	specMap, ok := toStringMap(dataMap["spec"])
	if !ok {
		klog.V(2).Info("Resource data has no spec field")
		return false
	}
	if specMap["resources"] == nil {
		klog.V(2).Info("Resource spec has no resources field")
		return false
	}
	return true
}

// getLargestSizeFromCRs determines the largest size across all CommonService CRs
func (r *CommonServiceReconciler) getLargestSizeFromCRs(ctx context.Context) (string, error) {
	csReq, err := labels.NewRequirement(constant.CsClonedFromLabel, selection.DoesNotExist, []string{})
	if err != nil {
		return "", err
	}
	csObjectList := &apiv3.CommonServiceList{}
	if err := r.Client.List(ctx, csObjectList, &client.ListOptions{
		LabelSelector: labels.NewSelector().Add(*csReq),
	}); err != nil {
		return "", err
	}

	sizePriority := map[string]int{
		"starterset": 0,
		"starter":    0,
		"small":      1,
		"medium":     2,
		"large":      3,
	}

	largestSize := ""
	largestPriority := -1

	for _, cs := range csObjectList.Items {
		if cs.GetDeletionTimestamp() != nil {
			continue
		}

		csSize := cs.Spec.Size
		if priority, ok := sizePriority[csSize]; ok {
			klog.Infof("CommonService CR %s/%s has size: %s (priority: %d)", cs.Namespace, cs.Name, csSize, priority)
			if priority > largestPriority {
				largestPriority = priority
				largestSize = csSize
				klog.Infof("New largest size found: %s (priority: %d)", largestSize, largestPriority)
			}
		} else if csSize != "" {
			klog.Infof("CommonService CR %s/%s has custom size configuration (not a predefined size)", cs.Namespace, cs.Name)
		}
	}

	if largestSize == "" {
		klog.Info("No predefined size found in any CommonService CR, will use starterset")
		return "starterset", nil
	}

	klog.Infof("FINAL DECISION: Largest size across all CommonService CRs is: %s (priority: %d)", largestSize, largestPriority)
	return largestSize, nil
}

func (r *CommonServiceReconciler) getExtremeizes(ctx context.Context, opconServices, ruleSlice []interface{}, extreme Extreme) ([]interface{}, error) {
	// First, determine the largest size from all CommonService CRs
	largestSize, err := r.getLargestSizeFromCRs(ctx)
	if err != nil {
		return []interface{}{}, err
	}

	// Fetch all the CommonService instances
	csReq, err := labels.NewRequirement(constant.CsClonedFromLabel, selection.DoesNotExist, []string{})
	if err != nil {
		return []interface{}{}, err
	}
	csObjectList := &apiv3.CommonServiceList{}
	if err := r.Client.List(ctx, csObjectList, &client.ListOptions{
		LabelSelector: labels.NewSelector().Add(*csReq),
	}); err != nil {
		return []interface{}{}, err
	}

	klog.Infof("Found %d CommonService CRs to process for extreme size selection (extreme=%s, largest size=%s)", len(csObjectList.Items), extreme, largestSize)

	var configSummary []interface{}
	tmpConfigsSlice := make(map[int][]interface{})
	serviceControllerMappingSummary := make(map[string]string)
	for i, cs := range csObjectList.Items {
		if cs.GetDeletionTimestamp() != nil {
			klog.V(2).Infof("Skipping CommonService CR %s/%s (marked for deletion)", cs.Namespace, cs.Name)
			continue
		}

		// Override the CR's size with the largest size if a predefined size was found
		originalSize := cs.Spec.Size
		if largestSize != "" {
			cs.Spec.Size = largestSize
			klog.Infof("Processing CommonService CR %s/%s: overriding size from '%s' to largest size '%s'", cs.Namespace, cs.Name, originalSize, largestSize)
		} else {
			klog.Infof("Processing CommonService CR %s/%s (size=%s) - index %d", cs.Namespace, cs.Name, cs.Spec.Size, i)
		}

		csConfigs, serviceControllerMapping, err := ExtractCommonServiceConfigs(&cs, r.CSData.ServicesNs)
		if err != nil {
			return []interface{}{}, err
		}

		serviceControllerMappingSummary = mergeProfileController(serviceControllerMappingSummary, serviceControllerMapping)
		tmpConfigsSlice[i] = csConfigs
	}
	klog.Infof("Merging %d CommonService CR configurations into summary", len(tmpConfigsSlice))
	for i, csConfigs := range tmpConfigsSlice {
		klog.V(2).Infof("Merging configuration set %d into summary", i)
		configSummary = aggregateCSCRs(configSummary, csConfigs, ruleSlice, serviceControllerMappingSummary, r.CSData.ServicesNs)
	}

	for _, opService := range opconServices {
		crSummary := getItemByName(configSummary, opService.(map[string]interface{})["name"].(string))

		rules := getItemByName(ruleSlice, opService.(map[string]interface{})["name"].(string))
		serviceController := serviceControllerMappingSummary["profileController"]
		if controller, ok := serviceControllerMappingSummary[opService.(map[string]interface{})["name"].(string)]; ok {
			serviceController = controller
		}

		if opService.(map[string]interface{})["spec"] != nil {
			for cr, spec := range opService.(map[string]interface{})["spec"].(map[string]interface{}) {
				if _, ok := nonDefaultProfileController[serviceController]; ok {
					// clean up OperandConfig
					opService.(map[string]interface{})["spec"].(map[string]interface{})[cr] = resetResourceInTemplate(spec.(map[string]interface{}), cr, rules)
				}
				if crSummary == nil || crSummary.(map[string]interface{})["spec"] == nil || crSummary.(map[string]interface{})["spec"].(map[string]interface{})[cr] == nil {
					continue
				}
				serviceForCR := crSummary.(map[string]interface{})["spec"].(map[string]interface{})[cr].(map[string]interface{})
				// shrinkSize now returns a new map with extreme values selected
				klog.V(2).Infof("Applying extreme size (%s) for operator %s, CR %s", extreme, opService.(map[string]interface{})["name"], cr)
				opService.(map[string]interface{})["spec"].(map[string]interface{})[cr] = shrinkSize(spec.(map[string]interface{}), serviceForCR, extreme)
			}
		}

		if opService.(map[string]interface{})["resources"] != nil {
			if opResources, ok := opService.(map[string]interface{})["resources"].([]interface{}); ok {
				for i, opResource := range opResources {
					// get resource by checking apiVersion, kind, name, namespace
					var apiVersion, kind, name, namespace string
					if opResource.(map[string]interface{})["apiVersion"] != nil {
						apiVersion = opResource.(map[string]interface{})["apiVersion"].(string)
					}
					if opResource.(map[string]interface{})["kind"] != nil {
						kind = opResource.(map[string]interface{})["kind"].(string)
					}
					if opResource.(map[string]interface{})["name"] != nil {
						name = opResource.(map[string]interface{})["name"].(string)
					}
					if opResource.(map[string]interface{})["namespace"] != nil {
						namespace = opResource.(map[string]interface{})["namespace"].(string)
					}
					// check if above 4 fields are all set
					if apiVersion == "" || kind == "" || name == "" {
						klog.Warningf("Skipping merging resource %s/%s/%s/%s, because apiVersion, kind or name is not set", apiVersion, kind, name, namespace)
						continue
					}
					// check if namespace is set, if not, set it to OperandConfig namespace
					if namespace == "" {
						namespace = r.CSData.ServicesNs
					}

					if crSummary == nil || crSummary.(map[string]interface{})["resources"] == nil {
						continue
					}

					summarizedRes := getItemByGVKNameNamespace(crSummary.(map[string]interface{})["resources"].([]interface{}), r.CSData.ServicesNs, apiVersion, kind, name, namespace)
					if summarizedRes != nil {
						if _, ok := nonDefaultProfileController[serviceController]; ok {
							if isOpResourceExists(summarizedRes) {
								klog.V(2).Info("Clearing CPU limits for non-default profile controller in summarized resource")
								summarizedRes.(map[string]interface{})["data"].(map[string]interface{})["spec"].(map[string]interface{})["resources"].(map[string]interface{})["limits"].(map[string]interface{})["cpu"] = struct{}{}
							}
						}
						// shrinkSize now returns a new map with extreme values selected
						opResources[i] = shrinkSize(opResource.(map[string]interface{}), summarizedRes.(map[string]interface{}), extreme)
					}
				}
				opService.(map[string]interface{})["resources"] = opResources
			}
		}
	}

	return opconServices, nil
}

func (r *CommonServiceReconciler) handleDelete(ctx context.Context) error {
	opcon := util.NewUnstructured("operator.ibm.com", "OperandConfig", "v1alpha1")
	opconKey := types.NamespacedName{
		Name:      "common-service",
		Namespace: r.Bootstrap.CSData.ServicesNs,
	}
	if err := r.Reader.Get(ctx, opconKey, opcon); err != nil {
		klog.Errorf("failed to get OperandConfig %s: %v", opconKey.String(), err)
		return err
	}

	opconServices := opcon.Object["spec"].(map[string]interface{})["services"].([]interface{})

	// Convert rules string to slice
	ruleSlice, err := convertStringToSlice(rules.ConfigurationRules)
	if err != nil {
		return err
	}
	opconServices, err = r.getExtremeizes(ctx, opconServices, ruleSlice, Min)
	if err != nil {
		return err
	}

	opcon.Object["spec"].(map[string]interface{})["services"] = opconServices

	if err := r.Update(ctx, opcon); err != nil {
		klog.Errorf("failed to update OperandConfig %s: %v", opconKey.String(), err)
		return err
	}

	return nil
}

func convertStringToSlice(str string) ([]interface{}, error) {

	jsonSpec, err := utilyaml.YAMLToJSON([]byte(str))
	if err != nil {
		return nil, fmt.Errorf("failed to convert yaml to json: %v", err)
	}

	// Create a slice
	var slice []interface{}
	// Convert sizes string to slice
	err = json.Unmarshal(jsonSpec, &slice)
	if err != nil {
		return nil, fmt.Errorf("failed to convert string to slice: %v", err)
	}

	return slice, nil
}

func getItemByName(slice []interface{}, name string) interface{} {
	for _, item := range slice {
		if item.(map[string]interface{})["name"].(string) == name {
			return item
		}
	}
	return nil
}

func setSpecByName(slice []interface{}, name string, spec interface{}) []interface{} {
	for _, item := range slice {
		if item.(map[string]interface{})["name"].(string) == name {
			item.(map[string]interface{})["spec"] = spec
			return slice
		}
	}
	newItem := map[string]interface{}{
		"name": name,
		"spec": spec,
	}
	return append(slice, newItem)
}

func setResByName(slice []interface{}, name string, resources []interface{}) []interface{} {
	for _, item := range slice {
		if item.(map[string]interface{})["name"].(string) == name {
			item.(map[string]interface{})["resources"] = resources
			return slice
		}
	}
	newItem := map[string]interface{}{
		"name":      name,
		"resources": resources,
	}
	return append(slice, newItem)
}

// Check if the request's NamespacedName is the "master" CR
func (r *CommonServiceReconciler) checkNamespace(key string) bool {
	return key == r.Bootstrap.CSData.OperatorNs+"/common-service"
}

// updatePhase sets the current Phase status.
func (r *CommonServiceReconciler) updatePhase(ctx context.Context, instance *apiv3.CommonService, status string) error {
	instance.Status.Phase = status
	return r.Client.Status().Update(ctx, instance)
}

func resetResourceInTemplate(changedMap map[string]interface{}, cr string, rules interface{}) map[string]interface{} {
	var rulesForCR map[string]interface{}
	if rules != nil && rules.(map[string]interface{})["spec"] != nil && rules.(map[string]interface{})["spec"].(map[string]interface{})[cr] != nil {
		rulesForCR = rules.(map[string]interface{})["spec"].(map[string]interface{})[cr].(map[string]interface{})
	}
	for key := range changedMap {
		resetChangedMap(key, changedMap[key], rulesForCR, changedMap)
	}
	return changedMap
}

func resetChangedMap(key string, changedMap interface{}, rulesForCR, finalMap map[string]interface{}) {
	var rules interface{}
	if rulesForCR != nil {
		rules = rulesForCR[key]
	}
	if rules != nil {
		switch changedMap := changedMap.(type) {
		case map[string]interface{}:
			if _, ok := rules.(map[string]interface{}); ok {
				rulesRef := rules.(map[string]interface{})
				changedMapRef := changedMap
				for newKey := range changedMapRef {
					resetChangedMap(newKey, changedMapRef[newKey], rulesRef, finalMap[key].(map[string]interface{}))
				}
			}

		default:
			var requiredResetKeys = map[string]bool{
				"replicas": true,
				"cpu":      true,
				"memory":   true,
				// "profile":  true,
			}
			if _, ok := requiredResetKeys[key]; ok {
				delete(finalMap, key)
			}
		}
	}
}

func getItemByGVKNameNamespace(opResources []interface{}, opconNs, apiVersion, kind, name, namespace string) interface{} {
	for _, opResource := range opResources {
		if opResource.(map[string]interface{})["apiVersion"].(string) == apiVersion &&
			opResource.(map[string]interface{})["kind"].(string) == kind &&
			opResource.(map[string]interface{})["name"].(string) == name {
			if opResNs, ok := opResource.(map[string]interface{})["namespace"]; ok {
				if opResNs.(string) == namespace {
					return opResource
				}
			} else {
				if opconNs == namespace {
					return opResource
				}
			}
		}
	}
	return nil
}

// buildDesiredStateFromAllCRs aggregates configurations from all CommonService CRs
// to determine the complete desired state for OperandConfig
func (r *CommonServiceReconciler) buildDesiredStateFromAllCRs(ctx context.Context) ([]interface{}, map[string]string, error) {
	// Fetch all the CommonService instances
	csReq, err := labels.NewRequirement(constant.CsClonedFromLabel, selection.DoesNotExist, []string{})
	if err != nil {
		return nil, nil, err
	}
	csObjectList := &apiv3.CommonServiceList{}
	if err := r.Client.List(ctx, csObjectList, &client.ListOptions{
		LabelSelector: labels.NewSelector().Add(*csReq),
	}); err != nil {
		return nil, nil, err
	}

	// Convert rules string to slice
	ruleSlice, err := convertStringToSlice(rules.ConfigurationRules)
	if err != nil {
		return nil, nil, err
	}

	// PASS 1: Collect all features from all CRs (first non-empty value wins)
	klog.Info("PASS 1: Collecting features from all CommonService CRs")
	mergedFeatureCS := &apiv3.CommonService{
		Spec: apiv3.CommonServiceSpec{},
	}

	for _, cs := range csObjectList.Items {
		if cs.GetDeletionTimestamp() != nil {
			continue
		}

		// Collect autoScaleConfig (any true wins, otherwise false in the End)
		if cs.Spec.AutoScaleConfig != nil {
			if mergedFeatureCS.Spec.AutoScaleConfig == nil || *cs.Spec.AutoScaleConfig {
				mergedFeatureCS.Spec.AutoScaleConfig = cs.Spec.AutoScaleConfig
				klog.Infof("Collected autoScaleConfig=%t from CR %s/%s", *cs.Spec.AutoScaleConfig, cs.Namespace, cs.Name)
			}
		}

		// Collect storageClass (first non-empty wins)
		if mergedFeatureCS.Spec.StorageClass == "" && cs.Spec.StorageClass != "" {
			mergedFeatureCS.Spec.StorageClass = cs.Spec.StorageClass
			klog.Infof("Collected storageClass=%s from CR %s/%s", cs.Spec.StorageClass, cs.Namespace, cs.Name)
		}

		// Collect routeHost (first non-empty wins)
		if mergedFeatureCS.Spec.RouteHost == "" && cs.Spec.RouteHost != "" {
			mergedFeatureCS.Spec.RouteHost = cs.Spec.RouteHost
			klog.Infof("Collected routeHost=%s from CR %s/%s", cs.Spec.RouteHost, cs.Namespace, cs.Name)
		}

		// Collect defaultAdminUser (first non-empty wins)
		if mergedFeatureCS.Spec.DefaultAdminUser == "" && cs.Spec.DefaultAdminUser != "" {
			mergedFeatureCS.Spec.DefaultAdminUser = cs.Spec.DefaultAdminUser
			klog.Infof("Collected defaultAdminUser=%s from CR %s/%s", cs.Spec.DefaultAdminUser, cs.Namespace, cs.Name)
		}

		// Collect fipsEnabled (first true wins)
		if !mergedFeatureCS.Spec.FipsEnabled && cs.Spec.FipsEnabled {
			mergedFeatureCS.Spec.FipsEnabled = cs.Spec.FipsEnabled
			klog.Infof("Collected fipsEnabled=%t from CR %s/%s", cs.Spec.FipsEnabled, cs.Namespace, cs.Name)
		}

		// Collect enableInstanaMetricCollection (first true wins)
		if !mergedFeatureCS.Spec.EnableInstanaMetricCollection && cs.Spec.EnableInstanaMetricCollection {
			mergedFeatureCS.Spec.EnableInstanaMetricCollection = cs.Spec.EnableInstanaMetricCollection
			klog.Infof("Collected enableInstanaMetricCollection=%t from CR %s/%s", cs.Spec.EnableInstanaMetricCollection, cs.Namespace, cs.Name)
		}

		// Collect hugepages (first non-nil wins)
		if mergedFeatureCS.Spec.HugePages == nil && cs.Spec.HugePages != nil {
			mergedFeatureCS.Spec.HugePages = cs.Spec.HugePages.DeepCopy()
			klog.Infof("Collected hugepages from CR %s/%s", cs.Namespace, cs.Name)
		}

		// Collect APICatalog storageClass (first non-empty wins)
		if cs.Spec.Features != nil && cs.Spec.Features.APICatalog != nil && cs.Spec.Features.APICatalog.StorageClass != "" {
			if mergedFeatureCS.Spec.Features == nil {
				mergedFeatureCS.Spec.Features = &apiv3.Features{}
			}
			if mergedFeatureCS.Spec.Features.APICatalog == nil {
				mergedFeatureCS.Spec.Features.APICatalog = &apiv3.APICatalog{}
			}
			if mergedFeatureCS.Spec.Features.APICatalog.StorageClass == "" {
				mergedFeatureCS.Spec.Features.APICatalog.StorageClass = cs.Spec.Features.APICatalog.StorageClass
				klog.Infof("Collected APICatalog storageClass=%s from CR %s/%s", cs.Spec.Features.APICatalog.StorageClass, cs.Namespace, cs.Name)
			}
		}

		// Collect labels (merge all)
		if cs.Spec.Labels != nil && len(cs.Spec.Labels) > 0 {
			if mergedFeatureCS.Spec.Labels == nil {
				mergedFeatureCS.Spec.Labels = make(map[string]string)
			}
			for k, v := range cs.Spec.Labels {
				if _, exists := mergedFeatureCS.Spec.Labels[k]; !exists {
					mergedFeatureCS.Spec.Labels[k] = v
					klog.Infof("Collected label %s=%s from CR %s/%s", k, v, cs.Namespace, cs.Name)
				}
			}
		}

		// Collect csPostgreSQLReplica (first non-nil wins; only one allowed per tenant)
		if mergedFeatureCS.Spec.CSPostgreSQLReplica == nil && cs.Spec.CSPostgreSQLReplica != nil {
			mergedFeatureCS.Spec.CSPostgreSQLReplica = cs.Spec.CSPostgreSQLReplica.DeepCopy()
			klog.Infof("Collected csPostgreSQLReplica from CR %s/%s (source=%s)", cs.Namespace, cs.Name, cs.Spec.CSPostgreSQLReplica.Replica.Source)
		}
	}

	// Default autoScaleConfig to false if not set
	if mergedFeatureCS.Spec.AutoScaleConfig == nil {
		mergedFeatureCS.Spec.AutoScaleConfig = new(bool) // false
	}

	// PASS 2: Apply collected global features to ALL services (base layer)
	klog.Info("PASS 2: Applying collected global features to all services as base layer")
	var aggregatedConfigs []interface{}
	serviceControllerMappingSummary := make(map[string]string)

	featureConfigs, _, err := ExtractCommonServiceConfigs(mergedFeatureCS, r.CSData.ServicesNs)
	if err != nil {
		klog.Errorf("Failed to extract feature configs: %v", err)
	} else if len(featureConfigs) > 0 {
		klog.Infof("Applying %d global feature configs as base layer", len(featureConfigs))
		aggregatedConfigs = aggregateCSCRs(aggregatedConfigs, featureConfigs, ruleSlice, serviceControllerMappingSummary, r.CSData.ServicesNs)
	}

	// PASS 3: Apply service-specific configurations (override layer)
	klog.Info("PASS 3: Applying service-specific configurations as override layer")
	for _, cs := range csObjectList.Items {
		if cs.GetDeletionTimestamp() != nil {
			continue
		}

		// Extract service-specific configs (no global features like storageClass)
		csConfigs, serviceControllerMapping, err := ExtractServiceSpecificConfigs(&cs, r.CSData.ServicesNs)
		if err != nil {
			klog.Errorf("Failed to extract service-specific configs from CommonService %s/%s: %v", cs.Namespace, cs.Name, err)
			continue
		}

		serviceControllerMappingSummary = mergeProfileController(serviceControllerMappingSummary, serviceControllerMapping)
		aggregatedConfigs = aggregateCSCRs(aggregatedConfigs, csConfigs, ruleSlice, serviceControllerMappingSummary, r.CSData.ServicesNs)
	}

	return aggregatedConfigs, serviceControllerMappingSummary, nil
}
