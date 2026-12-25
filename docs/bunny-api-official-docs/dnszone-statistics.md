> ## Documentation Index
> Fetch the complete documentation index at: https://bunny.net/docs/llms.txt
> Use this file to discover all available pages before exploring further.

# Get DNS Query Statistics

> Scoped API key permission:

- `DnsZone.Statistics`



## OpenAPI

````yaml https://core-api-public-docs.b-cdn.net/docs/v3/public.json get /dnszone/{id}/statistics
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
  /dnszone/{id}/statistics:
    get:
      tags:
        - DNS Zone
        - Statistics
      summary: Get DNS Query Statistics
      description: |-
        Scoped API key permission:

        - `DnsZone.Statistics`
      operationId: GetDnsZoneStatisticsEndpoint_Statistics
      parameters:
        - name: id
          in: path
          required: true
          description: The ID of the DNS Zone for which the statistics will be returned
          schema:
            type: integer
            format: int64
          x-position: 1
        - name: dateFrom
          in: query
          description: >-
            (Optional) The start date of the statistics. If no value is passed,
            the last 30 days will be returned
          schema:
            type: string
            format: date-time
            nullable: true
          x-position: 2
        - name: dateTo
          in: query
          description: >-
            (Optional) The end date of the statistics. If no value is passed,
            the last 30 days will be returned
          schema:
            type: string
            format: date-time
            nullable: true
          x-position: 3
      responses:
        '200':
          description: Returns the statistics for the DNS Zone with the given ID
          content:
            application/json:
              schema:
                $ref: '#/components/schemas/DnsZoneStatisticsModel'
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
    DnsZoneStatisticsModel:
      type: object
      additionalProperties: false
      properties:
        TotalQueriesServed:
          type: integer
          format: int64
        QueriesServedChart:
          type: object
          nullable: true
          additionalProperties:
            type: number
            format: double
        NormalQueriesServedChart:
          type: object
          nullable: true
          additionalProperties:
            type: number
            format: double
        SmartQueriesServedChart:
          type: object
          nullable: true
          additionalProperties:
            type: number
            format: double
        QueriesByTypeChart:
          type: object
          nullable: true
          additionalProperties:
            type: integer
            format: int64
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