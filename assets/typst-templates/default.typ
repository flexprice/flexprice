#let parse-date = (date-str) => {
  let parts = date-str.split("-")
  if parts.len() != 3 {
    panic(
      "Invalid date string: " + date-str + "\n" +
      "Expected format: YYYY-MM-DD"
    )
  }
  datetime(
    year: int(parts.at(0)),
    month: int(parts.at(1)),
    day: int(parts.at(2)),
  )
}

#let format-date = (date) => {
  let month-names = (
    "Jan", "Feb", "Mar", "Apr", "May", "Jun",
    "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"
  )

  let day = if date.day() < 10 {
    "0" + str(date.day())
  } else {
    str(date.day())
  }
  let month = month-names.at(date.month() - 1)
  let year = str(date.year())

  day + " " + month + " " + year
}


#let format-number = (num, precision: 2) => {
  let str-num = str(num)
  let parts = str-num.split(".")
  let integer-part = str(parts.at(0))
  let decimal-part = if parts.len() > 1 { 
    let raw-decimal = parts.at(1)
    // Ensure exactly the specified precision decimal places
    if raw-decimal.len() < precision {
      let zeros = ""
      for i in range(precision - raw-decimal.len()) {
        zeros += "0"
      }
      raw-decimal + zeros
    } else if raw-decimal.len() > precision {
      raw-decimal.slice(0, precision)
    } else {
      raw-decimal
    }
  } else { 
    let zeros = ""
    for i in range(precision) {
      zeros += "0"
    }
    zeros
  }

  // Add commas every 3 digits from the right
  let chars = integer-part.rev().clusters()
  let result = ""
  for (i, c) in chars.enumerate() {
    if calc.rem-euclid(i, 3) == 0 and i != 0 {
      result += ","
    }
    result += c
  }

  if precision > 0 {
    result.rev() + "." + decimal-part
  } else {
    result.rev()
  }
}

#let format-currency = (num, precision: 2) => {
  let multiplier = calc.pow(10.0, precision)
  let rounded = calc.round(num * multiplier) / multiplier
  format-number(rounded, precision: precision)
}

// A rate carries its own precision, not the currency's: 8.375% must not print as 8.38%. Only
// the third place is dropped when it is a zero, so an ordinary rate still reads as 10.00%.
#let format-rate = (num) => {
  let s = format-number(num, precision: 3)
  if s.ends-with("0") { s = s.slice(0, -1) }
  s
}

// Define the default-invoice function
// Renders the registered tax numbers under a party's address. A compliant VAT invoice carries
// both the seller's and the buyer's.
#let tax-id-lines = (tax-ids) => {
  if tax-ids == none { return }
  for id in tax-ids {
    linebreak()
    text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#upper(id.type.replace("_", " ")): #id.value]
  }
}

// Logo fits 1.4cm tall, narrowed for very wide logos so it never passes 6cm.
#let brand-logo(path) = context {
  let size = measure(image(path))
  if size.width / size.height * 1.4cm > 6cm {
    image(path, width: 6cm)
  } else {
    image(path, height: 1.4cm)
  }
}

#let brand-icon-and-name(path, name) = grid(
  columns: (auto, auto),
  gutter: 0.6em,
  align: horizon,
  image(path, height: 1.1cm),
  text(weight: "bold", size: 1.3em)[#name],
)

#let default-invoice(
  language: "en",
  currency: "$",
  precision: 2,
  title: none,
  banner-image: none,
  invoice-status: "DRAFT",       // DRAFT, FINALIZED, VOIDED
  invoice-number: none,
  issuing-date: "",
  due-date: none,
  service-period: none,              // Service period for billing
  amount-due: 0,  
  notes: "",
  biller: (:),                  // Company info
  recipient: (:),               // Customer info
  keywords: (),
  styling: (:),                 // font, font-size, margin (sets defaults below)
  items: (),                    // Line items
  applied-taxes: (),            // Applied taxes breakdown
  tax-notice: "",               // Statement the invoice must carry, e.g. reverse charge
  applied-discounts: (),        // Applied discounts breakdown
  subtotal: 0,                  // Subtotal before discounts and tax
  discount: 0,                  // Total discounts
  total-prepaid-credits-applied: 0,  // Total prepaid credits applied
  tax: 0,                       // Total tax
  billing-period: "",           // Billing period (e.g., "monthly", "yearly")
  description: "",             // Invoice description
  amount-paid: 0,               // Amount already paid
  amount-remaining: 0,          // Amount remaining to be paid
  payment-status: "",           // Payment status (pending, succeeded, etc.)
  invoice-type: "",             // Invoice type (subscription, one_time, etc.)
  doc,
) = {
  // Go nil slices marshal as JSON null; .at(..., default: ()) only applies when the key is missing.
  let items = if items == none { () } else { items }
  let applied-taxes = if applied-taxes == none { () } else { applied-taxes }
  let applied-discounts = if applied-discounts == none { () } else { applied-discounts }

  // Set styling defaults
  styling.font = styling.at("font", default: "Inter")
  styling.font-size = styling.at("font-size", default: 9pt)
  styling.primary-color = styling.at("primary-color", default: rgb("#000000"))
  styling.margin = styling.at("margin", default: (
    top: 12mm,
    right: 10mm,
    bottom: 10mm,
    left: 10mm,
  ))
  styling.line-color = styling.at("line-color", default: rgb("#e0e0e0"))
  styling.secondary-color = rgb(styling.at("secondary-color", default: rgb("#707070")))
  styling.table-header-bg = rgb("#f8f9fa")
  styling.table-header-color = rgb("#2c3e50")
  styling.table-header-border = rgb("#dee2e6")

  // Set document properties
  let issuing-date-value = if issuing-date != "" { issuing-date }
        else { datetime.today().display("[year]-[month]-[day]") }

  // Initialize service period from items if not provided
  let service-period-value = if service-period != none { 
    service-period 
  } else if items.len() > 0 {
    // Items come sorted by name, so the first says nothing about the rest: cover every item's period.
    let items-with-period = items.filter(item => 
      item.at("period_start", default: "") != "" and item.at("period_end", default: "") != ""
    )
    if items-with-period.len() > 0 {
      let period-start = items-with-period.map(item => item.period_start).sorted().first()
      let period-end = items-with-period.map(item => item.period_end).sorted().last()
      format-date(parse-date(period-start)) + " - " + format-date(parse-date(period-end))
    } else {
      "--"
    }
  } else {
    "--"
  }

  set document(
    title: if title != none { title } else { "Invoice " + invoice-number },
    keywords: keywords,
    date: parse-date(issuing-date-value),
  )

  set page(
    margin: styling.margin,
    numbering: none,
  )

  set text(
    font: styling.font,
    size: styling.font-size,
  )

  set table(stroke: none)

  // Document header with banner image if provided
  if banner-image != none {
    grid(
      columns: (1fr, auto),
      align: (left + horizon, right + horizon),
      gutter: 0em,
      [
        #banner-image
      ],
      [
        #text(weight: "medium", size: 1.6em)[Invoice]
      ]
    )
    v(0.8em)
  } else {
    text(weight: "bold", size: 2.2em, fill: styling.primary-color)[Invoice]
  }

  v(0.8em)

  // Invoice details in vertical format
  [
    #text(weight: "medium", size: 10pt)[Invoice number:] #text(weight: "regular", size: 10pt, fill: rgb("#666666"))[#invoice-number] \
    #text(weight: "medium", size: 10pt)[Date of issue:] #text(weight: "regular", size: 10pt, fill: rgb("#666666"))[#issuing-date-value] \
    #text(weight: "medium", size: 10pt)[Date due:] #text(weight: "regular", size: 10pt, fill: rgb("#666666"))[#due-date] \
    #text(weight: "medium", size: 10pt)[Service period:] #text(weight: "regular", size: 10pt, fill: rgb("#666666"))[#service-period-value]
  ]

  line(length: 100%, stroke: 0.5pt + styling.line-color)

  v(1.2em)

  // Biller and Recipient Information
  grid(
    columns: (1fr, 1fr),
    gutter: 0.8em,
    [
      #text(weight: "semibold", size: 11pt)[From]
      #v(0.3em)
      #text(weight: "semibold", size: 10pt)[#biller.name] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#biller.at("email", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#biller.at("address", default: (:)).at("street", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#biller.at("address", default: (:)).at("city", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#biller.at("address", default: (:)).at("state", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#biller.at("address", default: (:)).at("postal-code", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#biller.at("address", default: (:)).at("country", default: "--")]
      #tax-id-lines(biller.at("tax_ids", default: none))
    ],
    [
      #text(weight: "semibold", size: 11pt)[Bill to]
      #v(0.3em)
      #text(weight: "semibold", size: 10pt)[#recipient.name] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#recipient.at("email", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#recipient.at("address", default: (:)).at("street", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#recipient.at("address", default: (:)).at("city", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#recipient.at("address", default: (:)).at("state", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#recipient.at("address", default: (:)).at("postal-code", default: "--")] \
      #text(weight: "regular", size: 9pt, fill: rgb("#666666"))[#recipient.at("address", default: (:)).at("country", default: "--")]
      #tax-id-lines(recipient.at("tax_ids", default: none))
    ]
  )

  v(1.5em)
  let last-group = ""
  
  // Display items
  for (i, item) in items.enumerate() {
    let group-name = item.at("group", default: "")
    let normalized-group = if group-name == "" or group-name == "--" { "" } else { group-name }
    
    // Show group header when group changes from empty to a group, or when group name changes
    if normalized-group != "" and normalized-group != last-group {
      if i > 0 {
        v(0.5em)
      }
      table(
        columns: (3fr, 1.5fr, 0.8fr, 1.2fr),
        inset: (top: 8pt, bottom: 8pt, left: 8pt, right: 8pt),
        align: left,
        fill: rgb("#e9ecef"),
        stroke: (x, y) => (
          bottom: 1pt + rgb("#d0d5db"),
        ),
        [#text(weight: "semibold", size: 10pt, fill: rgb("#2c3e50"))[#normalized-group]],
        [],
        [],
        []
      )
    }
    
    let line-total = item.amount
    let amount-display = if line-total < 0 {
      [−#currency #format-currency(calc.abs(line-total), precision: precision)]
    } else {
      [#currency #format-currency(line-total, precision: precision)]
    }
    
    let has_period = item.at("period_start", default: "") != "" and item.at("period_end", default: "") != ""
    let interval = if has_period {
      [#format-date(parse-date(item.at("period_start"))) - #format-date(parse-date(item.at("period_end")))]
    } else {
      "-"
    }
    
    if i == 0 {
      // Add header only for the first item
      table(
        columns: (3fr, 1.5fr, 0.8fr, 1.2fr),
        inset: (top: 12pt, bottom: 12pt, left: 8pt, right: 8pt),
        align: (left, left, center, right),
        fill: (x, y) => if y == 0 { rgb("#f8f9fa") } else { white },
        stroke: (x, y) => (
          bottom: if y == 0 { 1pt + rgb("#e9ecef") } else { 0.5pt + rgb("#e9ecef") },
        ),
      table.header(
        [#text(weight: "semibold", size: 10pt, fill: rgb("#2c3e50"))[Item]],
        [#text(weight: "semibold", size: 10pt, fill: rgb("#2c3e50"))[Interval]],
        [#text(weight: "semibold", size: 10pt, fill: rgb("#2c3e50"))[Quantity]],
        [#text(weight: "semibold", size: 10pt, fill: rgb("#2c3e50"))[Amount]],
      ),
        [#item.at("display_name", default: item.at("plan_display_name", default: "Plan"))], 
        [#interval],
        [#item.at("quantity_display", default: format-number(item.quantity))],
        [#amount-display]
      )
    } else {
      table(
        columns: (3fr, 1.5fr, 0.8fr, 1.2fr),
        inset: (top: 10pt, bottom: 10pt, left: 8pt, right: 8pt),
        align: (left, left, center, right),
        fill: white,
        stroke: (x, y) => (
          bottom: 0.5pt + rgb("#e9ecef"),
        ),
        [#item.at("display_name", default: item.at("plan_display_name", default: "Plan"))], 
        [#interval],
        [#item.at("quantity_display", default: format-number(item.quantity))],
        [#amount-display]
      )
    }
    
    // Check if this item has usage breakdown and add it directly below
    let has_usage_breakdown = "usage_breakdown" in item and item.usage_breakdown != none and item.usage_breakdown.len() > 0
    
    if has_usage_breakdown {
      for usage_item in item.usage_breakdown {
        if "grouped_by" in usage_item {
          let grouped_by = usage_item.at("grouped_by", default: none)
          let cost = usage_item.at("cost", default: none)
          let usage = usage_item.at("usage", default: none)
          
          if grouped_by != none {
            let resource_name = grouped_by.at("resource_name", default: 
              grouped_by.at("type", default: 
                grouped_by.at("feature_id", default: 
                  grouped_by.at("source", default: "—"))))
            
            let cost_value = 0.0
            if cost != none {
              cost_value = float(str(cost))
            }
            
            let usage_value = 0.0
            if usage != none {
              usage_value = float(str(usage))
            }
            
            table(
              columns: (3fr, 1.5fr, 0.8fr, 1.2fr),
              inset: (top: 6pt, bottom: 6pt, left: 2em, right: 8pt),
              align: (left, left, center, right),
              fill: rgb("#f8f9fa"),
              stroke: none,
              [#text(size: 0.85em, fill: rgb("#666666"), weight: "regular")[└─ #resource_name]],
              [],
              [#text(size: 0.9em, weight: "medium")[#usage_item.at("usage_display", default: format-number(usage_value))]],
            [#text(size: 0.9em, weight: "medium")[#currency #format-currency(cost_value, precision: precision)]]
            )
          }
        }
      }
    }
    
    // Update last group and add spacing
    last-group = normalized-group
    if i < items.len() - 1 {
      v(0.5em)
    }
  }
  
  // End of line items with usage breakdowns

  v(1em)

  // Totals
  align(right,
    table(
      columns: 2,
      align: (left, right),
      inset: 6pt,
      stroke: none,
      // Always show subtotal
      [Subtotal], [#currency#format-currency(subtotal, precision: precision)],
      
      // Show discount row only if there's a discount
      ..if discount > 0 { ([Discount], [−#currency#format-currency(discount, precision: precision)]) } else { () },
      
      // Show prepaid credits applied row only if there's prepaid credits applied
      ..if total-prepaid-credits-applied > 0 { ([Prepaid Credits Applied], [−#currency#format-currency(total-prepaid-credits-applied, precision: precision)]) } else { () },
      
      // Show tax row only if there's tax
      ..if tax > 0 { ([Tax], [#currency#format-currency(tax, precision: precision)]) } else { () },
      
      table.hline(stroke: 0.5pt + black),
      [*Net Payable*], [*#currency#format-currency(amount-remaining, precision: precision)*],
      
      // Show payment information if payment status is not pending or if amount paid > 0
      ..if payment-status != "" and payment-status != "pending" and amount-paid > 0 {
        (
          table.hline(stroke: 0.5pt + rgb("#e0e0e0")),
          [Amount Paid], [#currency#format-currency(amount-paid, precision: precision)],
        )
      } else { () },
      
      // Show amount remaining if there's a remaining amount
      ..if amount-remaining > 0 {
        ([Amount Remaining], [#currency#format-currency(amount-remaining, precision: precision)])
      } else { () },
    )
  )

  v(2em)

  // Applied Discounts section (if any discounts were applied)
  if applied-discounts.len() > 0 {
    text(weight: "medium", size: 1.1em)[Applied Discounts]
    v(0.5em)

    table(
      columns: (1fr, 1fr, 1fr, 1fr, 1fr),
      inset: 8pt,
      align: (left, left, right, right, left),
      fill: white,
      stroke: (x, y) => (
        bottom: if y == 0 { 1pt + styling.line-color } else { 1pt + styling.line-color },
      ),
      table.header(
        [*Discount Name*],
        [*Type*],
        [*Value*],
        [*Discount Amount*],
        [*Line Item Ref.*],
      ),
      ..applied-discounts.map((discount) => {
        let value-display = if discount.type == "percentage" {
          [#format-currency(discount.value, precision: precision)%]
        } else {
          [#currency#format-currency(discount.value, precision: precision)]
        }
        
        (
          discount.discount_name,
          discount.type,
          value-display,
          [#currency#format-currency(discount.discount_amount, precision: precision)],
          discount.line_item_ref,
        )
      }).flatten(),
    )

    v(1em)
  }

  // Applied Taxes section (if any taxes were applied)
  if applied-taxes.len() > 0 {
    text(weight: "medium", size: 1.1em)[Applied Taxes]
    v(0.5em)

    table(
      columns: (1.5fr, 1fr, 1fr, 0.8fr, 0.7fr, 1fr, 1fr),
      inset: 7pt,
      align: (left, left, left, left, right, right, right),
      fill: white,
      stroke: (x, y) => (
        bottom: if y == 0 { 1pt + styling.line-color } else { 1pt + styling.line-color },
      ),
      table.header(
        [*Tax Name*],
        [*Code*],
        [*Jurisdiction*],
        [*Type*],
        [*Rate*],
        [*Taxable Amount*],
        [*Tax Amount*],
      ),
      ..applied-taxes.map((tax) => {
        // A rate of zero on anything but a percentage means none was reported, so the cell
        // stays empty rather than claiming the tax was charged at nothing.
        let rate-display = if tax.tax_type == "percentage" {
          [#format-rate(tax.tax_rate)%]
        } else if tax.tax_rate == 0 {
          []
        } else {
          [#currency#format-currency(tax.tax_rate, precision: precision)]
        }

        (
          tax.tax_name,
          tax.tax_code,
          tax.at("jurisdiction", default: ""),
          tax.tax_type,
          rate-display,
          [#currency#format-currency(tax.taxable_amount, precision: precision)],
          [#currency#format-currency(tax.tax_amount, precision: precision)],
        )
      }).flatten(),
    )

    v(1em)
  }

  // Payment information
  if invoice-status == "FINALIZED" {
    text(weight: "medium", size: 1.1em)[Payment Information]
    v(0.8em)

    [We kindly request that you complete the payment by the due date of #due-date. Your prompt attention to this matter is greatly appreciated.]

    if "payment-instructions" in biller {
      v(0.5em)
      biller.payment-instructions
    }
  }

  // A statement the invoice must carry to be compliant, such as reverse charge. Printed
  // under the tax breakdown, where a reader looks for the tax.
  if tax-notice != "" {
    v(1em)
    text(weight: "medium")[#tax-notice]
  }

  // Notes and Description
  let has-notes = notes != ""
  let has-description = description != ""
  
  if has-notes or has-description {
    v(1em)
    text(weight: "medium", size: 1.1em)[Notes]
    v(0.5em)
    
    if has-description {
      description
      if has-notes {
        v(0.5em)
      }
    }
    
    if has-notes {
      notes
    }
  }

  // Footer
  v(3em)
  align(bottom,   align(center, text(size: 8pt)[
    #biller.name ⋅ 
    #{if biller.at("website", default: "") != "" {[#link("https://" + biller.website)[#biller.website] ⋅ ]}}
    #{if biller.at("help-email", default: "") != "" {[#link(biller.help-email)[#biller.help-email]]}}
  ]))

  doc
}