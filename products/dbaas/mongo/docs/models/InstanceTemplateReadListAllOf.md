# InstanceTemplateReadListAllOf

## Properties

|Name | Type | Description | Notes|
|------------ | ------------- | ------------- | -------------|
|**Id** | **string** | ID of the list of InstanceTemplate resources. | |
|**Type** | **string** | The type of the resource. | |
|**Href** | **string** | The URL of the list of InstanceTemplate resources. | |
|**Items** | Pointer to [**[]InstanceTemplateRead**](InstanceTemplateRead.md) | The list of InstanceTemplate resources. | [optional] |
|**Total** | **int32** | Total elements available in the pagination.  It can be used, for example, to display the total number of elements in a table.  | [readonly] |

## Methods

### NewInstanceTemplateReadListAllOf

`func NewInstanceTemplateReadListAllOf(id string, type_ string, href string, total int32, ) *InstanceTemplateReadListAllOf`

NewInstanceTemplateReadListAllOf instantiates a new InstanceTemplateReadListAllOf object
This constructor will assign default values to properties that have it defined,
and makes sure properties required by API are set, but the set of arguments
will change when the set of required properties is changed

### NewInstanceTemplateReadListAllOfWithDefaults

`func NewInstanceTemplateReadListAllOfWithDefaults() *InstanceTemplateReadListAllOf`

NewInstanceTemplateReadListAllOfWithDefaults instantiates a new InstanceTemplateReadListAllOf object
This constructor will only assign default values to properties that have it defined,
but it doesn't guarantee that properties required by API are set

### GetId

`func (o *InstanceTemplateReadListAllOf) GetId() string`

GetId returns the Id field if non-nil, zero value otherwise.

### GetIdOk

`func (o *InstanceTemplateReadListAllOf) GetIdOk() (*string, bool)`

GetIdOk returns a tuple with the Id field if it's non-nil, zero value otherwise
and a boolean to check if the value has been set.

### SetId

`func (o *InstanceTemplateReadListAllOf) SetId(v string)`

SetId sets Id field to given value.


### GetType

`func (o *InstanceTemplateReadListAllOf) GetType() string`

GetType returns the Type field if non-nil, zero value otherwise.

### GetTypeOk

`func (o *InstanceTemplateReadListAllOf) GetTypeOk() (*string, bool)`

GetTypeOk returns a tuple with the Type field if it's non-nil, zero value otherwise
and a boolean to check if the value has been set.

### SetType

`func (o *InstanceTemplateReadListAllOf) SetType(v string)`

SetType sets Type field to given value.


### GetHref

`func (o *InstanceTemplateReadListAllOf) GetHref() string`

GetHref returns the Href field if non-nil, zero value otherwise.

### GetHrefOk

`func (o *InstanceTemplateReadListAllOf) GetHrefOk() (*string, bool)`

GetHrefOk returns a tuple with the Href field if it's non-nil, zero value otherwise
and a boolean to check if the value has been set.

### SetHref

`func (o *InstanceTemplateReadListAllOf) SetHref(v string)`

SetHref sets Href field to given value.


### GetItems

`func (o *InstanceTemplateReadListAllOf) GetItems() []InstanceTemplateRead`

GetItems returns the Items field if non-nil, zero value otherwise.

### GetItemsOk

`func (o *InstanceTemplateReadListAllOf) GetItemsOk() (*[]InstanceTemplateRead, bool)`

GetItemsOk returns a tuple with the Items field if it's non-nil, zero value otherwise
and a boolean to check if the value has been set.

### SetItems

`func (o *InstanceTemplateReadListAllOf) SetItems(v []InstanceTemplateRead)`

SetItems sets Items field to given value.

### HasItems

`func (o *InstanceTemplateReadListAllOf) HasItems() bool`

HasItems returns a boolean if a field has been set.

### GetTotal

`func (o *InstanceTemplateReadListAllOf) GetTotal() int32`

GetTotal returns the Total field if non-nil, zero value otherwise.

### GetTotalOk

`func (o *InstanceTemplateReadListAllOf) GetTotalOk() (*int32, bool)`

GetTotalOk returns a tuple with the Total field if it's non-nil, zero value otherwise
and a boolean to check if the value has been set.

### SetTotal

`func (o *InstanceTemplateReadListAllOf) SetTotal(v int32)`

SetTotal sets Total field to given value.



