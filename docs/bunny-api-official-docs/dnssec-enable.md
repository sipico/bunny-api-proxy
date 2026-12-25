> ## Documentation Index
> Fetch the complete documentation index at: https://bunny.net/docs/llms.txt
> Use this file to discover all available pages before exploring further.

# Enable DNSSEC on a DNS Zone

> Scoped API key permission:

- `DnsZone.Update`



## OpenAPI

````yaml https://core-api-public-docs.b-cdn.net/docs/v3/public.json post /dnszone/{id}/dnssec
openapi: 3.0.0
info:
  title: bunny.net API
  description: >-
    <img src='https://bunny.net/v2/images/bunnynet-logo-dark.svg' style='width:
    200px;' alt='bunny.net Logo'>
                   Learn how to use the [bunny.net](https://bunny.net "bunny.net - The content delivery platform that truly hops.") API. Everything that can be done with the control panel can also be achieved with our API documented on this page. To learn how to use the storage API, have a look at our <a href='https://bunnycdnstorage.docs.apiary.io/#'>storage API documentation</a>
                   <h2>Third party API clients:</h2> 
                   <br/>
                   We currently do not maintain an official API library, but you can use one of the third party ones provided here:<br/><br/>
                   <a rel='nofollow' href='https://github.com/codewithmark/bunnycdn'>https://github.com/codewithmark/bunnycdn</a> (bunny.net PHP library, thanks to <a rel="nofollow" href='https://codewithmark.com'>Code With Mark</a>)
                   <br/><br/>
                   <i style='font-size: 11px;'><b>Note that third party clients are not maintained or developed by bunny.net so we unfortunately cannot offer support for them.</b></i>
  termsOfService: https://bunny.net/tos
  contact:
    name: bunny.net
    url: https://docs.bunny.net
    email: support@bunny.net
  version: 1.0.0
servers:
  - url: https://api.bunny.net
    description: bunny.net API Server
security:
  - AccessKey: []
  - bearer: []
tags:
  - name: Stream Video Library
  - name: User
  - name: AuditLog
  - name: Storage Zone
  - name: Statistics
  - name: Search
  - name: Scoped API Keys
  - name: Pull Zone
  - name: Pricing
  - name: Load Balancer
  - name: DNS Zone
  - name: DNSSEC
  - name: Billing
  - name: API Keys
  - name: Affiliate
  - name: Countries
  - name: Purge
  - name: Region
paths:
  /dnszone/{id}/dnssec:
    post:
      tags:
        - DNS Zone
        - DNSSEC
      summary: Enable DNSSEC on a DNS Zone
      description: |-
        Scoped API key permission:

        - `DnsZone.Update`
      operationId: ManageDnsZoneDnsSecEndpoint_EnableDnsSecDnsZone
      parameters:
        - name: id
          in: path
          required: true
          description: The ID of the DNS Zone for which DNSSEC will be enabled
          schema:
            type: integer
            format: int64
          x-position: 1
      responses:
        '200':
          description: Returns the DS record information for the DNS Zone with the given ID
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/DnsSecDsRecordModel'
        '401':
          description: The request authorization failed
        '404':
          description: The DNS Zone with the requested ID does not exist
        '500':
          description: Internal Server Error
      security:
        - Scoped API Key: []
        - AccessKey:
            - User
            - UserApi
            - SubuserAPIDns
            - SubuserDns
            - SubuserManage
            - SubuserAPIManage
            - ScopedApiKey
        - bearer:
            - User
            - UserApi
            - SubuserAPIDns
            - SubuserDns
            - SubuserManage
            - SubuserAPIManage
            - ScopedApiKey
components:
  schemas:
    DnsSecDsRecordModel:
      type: object
      additionalProperties: false
      properties:
        Enabled:
          type: boolean
        DsRecord:
          type: string
          nullable: true
        Digest:
          type: string
          nullable: true
        DigestType:
          type: string
          nullable: true
        Algorithm:
          type: integer
          format: int32
        PublicKey:
          type: string
          nullable: true
        KeyTag:
          type: integer
          format: int32
        Flags:
          type: integer
          format: int32
        DsConfigured:
          type: boolean
  securitySchemes:
    AccessKey:
      type: apiKey
      description: API Access Key authorization header
      name: AccessKey
      in: header
    bearer:
      type: apiKey
      description: Bearer token authorization header
      name: Authorization
      in: header
    Scoped API Key:
      type: apiKey
      description: >-
        A scoped API key with one of the permissions listed in the endpoint
        description.
      name: AccessKey
      in: header

````

This documentation is built and hosted on [Mintlify](https://mintlify.com), a developer documentation platform.