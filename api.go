package main

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

type Instance struct {
	ID                 string            `json:"id"`
	DisplayName        string            `json:"displayName"`
	Shape              string            `json:"shape"`
	LifecycleState     string            `json:"lifecycleState"`
	AvailabilityDomain string            `json:"availabilityDomain"`
	Region             string            `json:"region"`
	ShapeConfig        *ShapeConfig      `json:"shapeConfig,omitempty"`
	TimeCreated        string            `json:"timeCreated"`
	Metadata           map[string]string `json:"metadata,omitempty"`
}

type ShapeConfig struct {
	Ocpus       float64 `json:"ocpus"`
	MemoryInGBs float64 `json:"memoryInGBs"`
}

type AvailabilityDomain struct {
	Name string `json:"name"`
}

type Subnet struct {
	ID                     string `json:"id"`
	DisplayName            string `json:"displayName"`
	LifecycleState         string `json:"lifecycleState"`
	ProhibitPublicIPOnVnic bool   `json:"prohibitPublicIpOnVnic"`
	AvailabilityDomain     string `json:"availabilityDomain"` // 空 = 区域子网（推荐）
}

type Image struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

type VnicAttachment struct {
	VnicID         string `json:"vnicId"`
	LifecycleState string `json:"lifecycleState"`
}

type Vnic struct {
	PublicIP  string `json:"publicIp"`
	PrivateIP string `json:"privateIp"`
}

type LaunchDetails struct {
	AvailabilityDomain string            `json:"availabilityDomain"`
	CompartmentID      string            `json:"compartmentId"`
	DisplayName        string            `json:"displayName"`
	Shape              string            `json:"shape"`
	ShapeConfig        *ShapeConfig      `json:"shapeConfig,omitempty"`
	SourceDetails      map[string]any    `json:"sourceDetails"`
	CreateVnicDetails  map[string]any    `json:"createVnicDetails"`
	Metadata           map[string]string `json:"metadata"`
}

func (c *Client) ListADs(ctx context.Context, compartment string) ([]AvailabilityDomain, error) {
	var ads []AvailabilityDomain
	_, err := c.Do(ctx, http.MethodGet, c.IdentityURL+"/availabilityDomains"+qs("compartmentId", compartment), nil, &ads, nil)
	return ads, err
}

func (c *Client) ListInstances(ctx context.Context, compartment string) ([]Instance, error) {
	return listAll[Instance](ctx, c, c.CoreURL+"/instances"+qs("compartmentId", compartment, "limit", "100"))
}

func (c *Client) GetInstance(ctx context.Context, id string) (*Instance, error) {
	var in Instance
	_, err := c.Do(ctx, http.MethodGet, c.CoreURL+"/instances/"+esc(id), nil, &in, nil)
	return &in, err
}

func (c *Client) ListSubnets(ctx context.Context, compartment string) ([]Subnet, error) {
	return listAll[Subnet](ctx, c, c.CoreURL+"/subnets"+qs("compartmentId", compartment, "limit", "100"))
}

func (c *Client) FindImage(ctx context.Context, compartment, os, ver, shape string) (*Image, error) {
	var imgs []Image
	u := c.CoreURL + "/images" + qs("compartmentId", compartment, "operatingSystem", os,
		"operatingSystemVersion", ver, "shape", shape, "sortBy", "TIMECREATED", "sortOrder", "DESC", "limit", "1")
	if _, err := c.Do(ctx, http.MethodGet, u, nil, &imgs, nil); err != nil {
		return nil, err
	}
	if len(imgs) == 0 {
		return nil, nil
	}
	return &imgs[0], nil
}

// Launch 创建实例。retryToken 让同一请求可安全重放（网络超时后不会重复创建）。
func (c *Client) Launch(ctx context.Context, d *LaunchDetails, retryToken string) (*Instance, error) {
	var in Instance
	_, err := c.Do(ctx, http.MethodPost, c.CoreURL+"/instances", d, &in, map[string]string{"opc-retry-token": retryToken})
	if err != nil {
		return nil, err
	}
	return &in, nil
}

// PublicIP 等待实例 RUNNING 后查询主 VNIC 的公网 IP（尽力而为）。
func (c *Client) WaitPublicIP(ctx context.Context, compartment, instanceID string, timeout time.Duration) (state, ip string) {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if in, err := c.GetInstance(ctx, instanceID); err == nil {
			state = in.LifecycleState
			if state == "RUNNING" {
				break
			}
		}
		if sleepCtx(ctx, 10*time.Second) != nil {
			return
		}
	}
	for time.Now().Before(deadline.Add(time.Minute)) {
		atts, err := listAll[VnicAttachment](ctx, c, c.CoreURL+"/vnicAttachments"+qs("compartmentId", compartment, "instanceId", instanceID))
		if err == nil {
			for _, a := range atts {
				if a.LifecycleState != "ATTACHED" {
					continue
				}
				var v Vnic
				if _, err := c.Do(ctx, http.MethodGet, c.CoreURL+"/vnics/"+esc(a.VnicID), nil, &v, nil); err == nil {
					if v.PublicIP != "" {
						return state, v.PublicIP
					}
					ip = v.PrivateIP
				}
			}
		}
		if sleepCtx(ctx, 10*time.Second) != nil {
			return
		}
	}
	return
}

// ---------- 网络自动创建（CREATE_NETWORK=1） ----------

type ocidObj struct {
	ID                    string `json:"id"`
	LifecycleState        string `json:"lifecycleState"`
	DefaultRouteTableID   string `json:"defaultRouteTableId"`
	DefaultSecurityListID string `json:"defaultSecurityListId"`
}

func (c *Client) waitAvailable(ctx context.Context, path, id string) (*ocidObj, error) {
	for i := 0; i < 60; i++ {
		var o ocidObj
		if _, err := c.Do(ctx, http.MethodGet, c.CoreURL+path+"/"+esc(id), nil, &o, nil); err != nil {
			return nil, err
		}
		if o.LifecycleState == "AVAILABLE" {
			return &o, nil
		}
		if err := sleepCtx(ctx, 3*time.Second); err != nil {
			return nil, err
		}
	}
	return nil, fmt.Errorf("%s %s 一直未变为 AVAILABLE", path, id)
}

// CreatePublicNetwork 创建 VCN + Internet Gateway + 默认路由 + 公共子网，返回子网 OCID。
func (c *Client) CreatePublicNetwork(ctx context.Context, compartment string, logf func(string, ...any)) (string, error) {
	var vcn ocidObj
	if _, err := c.Do(ctx, http.MethodPost, c.CoreURL+"/vcns", map[string]any{
		"compartmentId": compartment, "cidrBlocks": []string{"10.0.0.0/16"},
		"displayName": "oci-hunter-vcn", "dnsLabel": "ocihunter",
	}, &vcn, nil); err != nil {
		return "", fmt.Errorf("创建 VCN 失败: %w", err)
	}
	v, err := c.waitAvailable(ctx, "/vcns", vcn.ID)
	if err != nil {
		return "", err
	}
	logf("  VCN 已创建: ...%s", tail(vcn.ID))

	var igw ocidObj
	if _, err := c.Do(ctx, http.MethodPost, c.CoreURL+"/internetGateways", map[string]any{
		"compartmentId": compartment, "vcnId": vcn.ID, "isEnabled": true, "displayName": "oci-hunter-igw",
	}, &igw, nil); err != nil {
		return "", fmt.Errorf("创建 Internet Gateway 失败: %w", err)
	}
	if _, err := c.waitAvailable(ctx, "/internetGateways", igw.ID); err != nil {
		return "", err
	}
	logf("  Internet Gateway 已创建")

	if _, err := c.Do(ctx, http.MethodPut, c.CoreURL+"/routeTables/"+esc(v.DefaultRouteTableID), map[string]any{
		"routeRules": []map[string]string{{"destination": "0.0.0.0/0", "destinationType": "CIDR_BLOCK", "networkEntityId": igw.ID}},
	}, nil, nil); err != nil {
		return "", fmt.Errorf("更新路由表失败: %w", err)
	}
	logf("  默认路由 -> Internet Gateway")

	var sn ocidObj
	if _, err := c.Do(ctx, http.MethodPost, c.CoreURL+"/subnets", map[string]any{
		"compartmentId": compartment, "vcnId": vcn.ID, "cidrBlock": "10.0.0.0/24",
		"displayName": "oci-hunter-public", "dnsLabel": "public", "prohibitPublicIpOnVnic": false,
		"routeTableId": v.DefaultRouteTableID,
	}, &sn, nil); err != nil {
		return "", fmt.Errorf("创建子网失败: %w", err)
	}
	if _, err := c.waitAvailable(ctx, "/subnets", sn.ID); err != nil {
		return "", err
	}
	logf("  公共子网已创建: ...%s", tail(sn.ID))
	return sn.ID, nil
}

func tail(s string) string {
	if len(s) <= 12 {
		return s
	}
	return s[len(s)-12:]
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
